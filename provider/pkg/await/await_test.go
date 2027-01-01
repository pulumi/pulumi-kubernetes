// Copyright 2021-2024, Pulumi Corporation.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package await

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/apimachinery/pkg/util/managedfields/managedfieldstest"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	kfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/restmapper"
	kubetesting "k8s.io/client-go/testing"
	"k8s.io/kube-openapi/pkg/validation/spec"
	"sigs.k8s.io/yaml"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/tokens"
	pulumirpc "github.com/pulumi/pulumi/sdk/v3/proto/go"

	"github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/await/condition"
	"github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/await/informers"
	"github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/await/internal"
	"github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/clients"
	"github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/clients/fake"
	"github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/cluster"
	fakehost "github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/host/fake"
	"github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/kinds"
	"github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/logging"
	"github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/metadata"
	"github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/openapi"
	"github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/watcher"
)

var (
	testServerVersion = &cluster.ServerVersion{Major: 1, Minor: 29}

	validPodUnstructured = &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":      "foo",
				"namespace": "default",
			},
			"spec": map[string]any{
				"containers": []any{
					map[string]any{
						"name":  "foo",
						"image": "nginx",
					},
				},
			},
		},
	}

	unreadyNode = &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Node",
			"metadata": map[string]any{
				"name": "foo",
			},
			"status": map[string]any{
				"conditions": []any{
					map[string]any{
						"type":   "Ready",
						"status": "False",
					},
				},
			},
		},
	}

	validClusterRoleUnstructured = &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "rbac.authorization.k8s.io/v1",
			"kind":       "ClusterRole",
			"metadata": map[string]any{
				"name": "foo",
			},
			"rules": []any{},
		},
	}

	deprecatedClusterRoleUnstructured = &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "rbac.authorization.k8s.io/v1beta1",
			"kind":       "ClusterRole",
			"metadata": map[string]any{
				"name": "foo",
			},
			"rules": []any{},
		},
	}
)

var (
	podGVR                = corev1.SchemeGroupVersion.WithResource("pods")
	serviceUnavailableErr = apierrors.NewServiceUnavailable("test")
	removedAPIErr         = &kinds.RemovedAPIError{}
)

func TestCreation(t *testing.T) {
	type testCtx struct {
		host   *fakehost.HostClient
		config *CreateConfig
		disco  *fake.SimpleDiscovery
		mapper *fake.SimpleRESTMapper
		client *fake.SimpleDynamicClient
	}
	type args struct {
		preview         bool
		serverSideApply bool
		resType         tokens.Type
		inputs          *unstructured.Unstructured
	}
	type client struct {
		RESTMapperF    func(mapper meta.ResettableRESTMapper) meta.ResettableRESTMapper
		GenericClientF func(client dynamic.Interface) dynamic.Interface
	}

	type expectF func(t *testing.T, ctx testCtx, actual *unstructured.Unstructured, err error)

	// awaiters

	touch := func(t *testing.T, ctx testCtx) awaiter {
		return func(cac awaitConfig) (*unstructured.Unstructured, error) {
			require.False(
				t,
				metadata.SkipAwaitLogic(cac.currentOutputs),
				"Await logic should not execute when SkipWait is set",
			)

			// get the live object from the fake API Server
			require.Equal(
				t,
				cac.currentOutputs.GetNamespace(),
				cac.currentOutputs.GetNamespace(),
				"Live object should have a namespace",
			)
			require.Equal(
				t,
				cac.currentOutputs.GetName(),
				cac.currentOutputs.GetName(),
				"Live object should have a name",
			)
			gvr, err := clients.GVRForGVK(cac.clientSet.RESTMapper, cac.currentOutputs.GroupVersionKind())
			require.NoError(t, err)
			live, err := ctx.client.Tracker().Get(gvr, cac.currentOutputs.GetNamespace(), cac.currentOutputs.GetName())
			require.NoError(t, err, "Live object should exist in the API Server")
			pod, ok := live.(*unstructured.Unstructured)
			require.True(t, ok)

			// mutate the live object to simulate a observable status update.
			err = unstructured.SetNestedField(pod.Object, "Running", "status", "phase")
			require.NoError(t, err)
			err = ctx.client.Tracker().Update(gvr, live, cac.currentOutputs.GetNamespace())
			require.NoError(t, err)
			return pod, nil
		}
	}

	awaitError := func(_ *testing.T, _ /* ctx */ testCtx) awaiter {
		return func(_ awaitConfig) (*unstructured.Unstructured, error) {
			return nil, serviceUnavailableErr
		}
	}

	awaitUnexpected := func(t *testing.T, _ /* ctx */ testCtx) awaiter {
		return func(_ /* cac */ awaitConfig) (*unstructured.Unstructured, error) {
			require.Fail(t, "Unexpected call to awaiter")
			return nil, nil
		}
	}

	// expectations

	failed := func(target error) expectF {
		return func(t *testing.T, _ /* ctx */ testCtx, _ /* actual */ *unstructured.Unstructured, err error) {
			require.ErrorAs(t, err, &target)
		}
	}
	previewed := func(ns, name string) expectF {
		return func(t *testing.T, _ /* ctx */ testCtx, actual *unstructured.Unstructured, err error) {
			require.NoError(t, err)
			require.NotNil(t, actual)
			require.Equal(t, ns, actual.GetNamespace(), "Object should have the expected namespace")
			require.Equal(t, name, actual.GetName(), "Object should have the expected name")
		}
	}
	created := func(ns, name string) expectF {
		return func(t *testing.T, ctx testCtx, actual *unstructured.Unstructured, err error) {
			require.NoError(t, err)
			require.NotNil(t, actual)
			require.Equal(t, ns, actual.GetNamespace(), "Object should have the expected namespace")
			require.Equal(t, name, actual.GetName(), "Object should have the expected name")

			gvr, err := clients.GVRForGVK(ctx.mapper, ctx.config.Inputs.GroupVersionKind())
			require.NoError(t, err)
			_, err = ctx.client.Tracker().Get(gvr, ns, name)
			require.NoError(t, err, "Live object should exist in the API Server")
		}
	}
	touched := func() expectF {
		return func(t *testing.T, _ /* ctx */ testCtx, actual *unstructured.Unstructured, err error) {
			require.NoError(t, err)
			actualPhase, ok, err := unstructured.NestedString(actual.Object, "status", "phase")
			require.NoError(t, err)
			require.True(t, ok, "Object should have a status.phase field")
			require.Equal(t, actualPhase, "Running", "Object should have status.phase of 'Running'")
		}
	}

	tests := []struct {
		name           string
		client         client
		args           args
		expect         []expectF
		genericEnabled bool
		awaiter        func(t *testing.T, ctx testCtx) awaiter
	}{
		{
			name: "AwaitError",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  validPodUnstructured,
			},
			awaiter: awaitError,
			expect:  []expectF{failed(serviceUnavailableErr)},
		},
		{
			name: "NoMatchError",
			client: client{
				RESTMapperF: func(mapper meta.ResettableRESTMapper) meta.ResettableRESTMapper {
					// return a mapper that returns a NoMatchError until it is reset
					return FlakyRESTMapper(mapper, &meta.NoResourceMatchError{PartialResource: podGVR})
				},
			},
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  validPodUnstructured,
			},
			awaiter: touch,
			expect:  []expectF{created("default", "foo" /* after retry */)},
		},
		{
			name: "ServiceUnavailable",
			client: client{
				RESTMapperF: func(mapper meta.ResettableRESTMapper) meta.ResettableRESTMapper {
					return FailedRESTMapper(mapper, serviceUnavailableErr)
				},
			},
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  validPodUnstructured,
			},
			expect: []expectF{failed(serviceUnavailableErr)},
		},
		{
			name: "RemovedAPI",
			args: args{
				resType: tokens.Type("kubernetes:rbac.authorization.k8s.io/v1beta1:ClusterRole"),
				inputs:  deprecatedClusterRoleUnstructured,
			},
			expect: []expectF{failed(removedAPIErr)},
		},
		{
			name: "Namespaced",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  validPodUnstructured,
			},
			awaiter: touch,
			expect:  []expectF{created("default", "foo"), touched()},
		},
		{
			name: "NonNamespaced",
			args: args{
				resType: tokens.Type("kubernetes:rbac.authorization.k8s.io/v1:ClusterRole"),
				inputs:  validClusterRoleUnstructured,
			},
			awaiter: touch,
			expect:  []expectF{created("", "foo"), touched()},
		},
		{
			name: "GenerateName",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  withGenerateName(validPodUnstructured),
			},
			awaiter: touch,
			expect:  []expectF{created("default", "foo-generated"), touched()},
		},
		{
			name: "SkipAwait",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  withSkipAwait(validPodUnstructured),
			},
			awaiter: awaitUnexpected,
			expect:  []expectF{created("default", "foo")},
		},
		{
			name: "NoAwaiter",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Node"),
				inputs:  unreadyNode,
			},
			awaiter: nil,
			expect:  []expectF{created("", "foo")},
		},
		{
			name: "GenericAwaiter",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Node"),
				inputs:  withReadyCondition(unreadyNode),
			},
			genericEnabled: true,
			expect:         []expectF{created("", "foo")},
		},
		{
			name: "AwaitError",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  validPodUnstructured,
			},
			awaiter: awaitError,
			expect:  []expectF{failed(serviceUnavailableErr)},
		},
		{
			name:   "Preview",
			client: client{
				// FUTURE: return a client that requires dry-run mode
			},
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  validPodUnstructured,
				preview: true,
			},
			awaiter: awaitUnexpected,
			expect:  []expectF{previewed("default", "foo")},
		},
		{
			name: "WaitFor",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  withWaitFor(validPodUnstructured),
			},
			awaiter: awaitUnexpected, // waitFor annotation takes precedence.
			expect:  []expectF{created("default", "foo")},
		},
		// FUTURE: test server-side apply (depends on https://github.com/kubernetes/kubernetes/issues/115598)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := &fakehost.HostClient{}
			client, disco, mapper, clientset := fake.NewSimpleDynamicClient()
			resources, err := openapi.GetResourceSchemasForClient(disco)
			require.NoError(t, err)

			if tt.client.GenericClientF != nil {
				client.GenericClient = tt.client.GenericClientF(client.GenericClient)
			}
			if tt.client.RESTMapperF != nil {
				client.RESTMapper = tt.client.RESTMapperF(client.RESTMapper)
			}
			if tt.genericEnabled {
				t.Setenv("PULUMI_K8S_AWAIT_ALL", "true")
			}

			urn := resource.NewURN(
				tokens.QName("teststack"),
				tokens.PackageName("testproj"),
				tokens.Type(""),
				tt.args.resType,
				"testresource",
			)
			config := CreateConfig{
				ProviderConfig: ProviderConfig{
					Context:           context.Background(),
					Host:              host,
					URN:               urn,
					InitialAPIVersion: corev1.SchemeGroupVersion.String(),
					FieldManager:      "test",
					ClusterVersion:    testServerVersion,
					ClientSet:         client,
					DedupLogger:       logging.NewLogger(context.Background(), host, urn),
					Resources:         resources,
					ServerSideApply:   tt.args.serverSideApply,
					awaiters:          map[string]awaitSpec{},
					Factories:         informers.NewFactories(t.Context()),
				},
				Inputs:  tt.args.inputs,
				Preview: tt.args.preview,
			}
			testCtx := testCtx{
				host:   host,
				config: &config,
				disco:  disco,
				mapper: mapper,
				client: clientset,
			}
			if tt.awaiter != nil {
				id := fmt.Sprintf("%s/%s", tt.args.inputs.GetAPIVersion(), tt.args.inputs.GetKind())
				config.awaiters[id] = awaitSpec{
					await: wrap(tt.awaiter(t, testCtx)),
				}
			}
			actual, err := Creation(config)
			for _, e := range tt.expect {
				e(t, testCtx, actual, err)
			}
		})
	}
}

// TestCreationBlocksUpsert tests that server-side apply creation uses
// client-side create (which returns AlreadyExists) when
// upsertExistingObjects is false (the default). This prevents silent
// upsert of existing objects that can lead to data loss.
func TestCreationBlocksUpsert(t *testing.T) {
	t.Parallel()

	existingPod := validPodUnstructured.DeepCopy()

	tests := []struct {
		name                  string
		resType               tokens.Type
		inputs                *unstructured.Unstructured
		objects               []runtime.Object
		ssa                   bool
		upsertExistingObjects bool
		expectError           string
	}{
		{
			// Default behavior: server-side apply with upsertExistingObjects
			// off uses client-side create, which returns AlreadyExists.
			name:        "Create fails when object already exists",
			resType:     tokens.Type("kubernetes:core/v1:Pod"),
			inputs:      validPodUnstructured,
			objects:     []runtime.Object{existingPod},
			ssa:         true,
			expectError: "already exists",
		},
		{
			// When upsertExistingObjects is on, server-side apply is used
			// for creates and the existing object is updated silently.
			name:                  "Create succeeds with upsertExistingObjects",
			resType:               tokens.Type("kubernetes:core/v1:Pod"),
			inputs:                withSkipAwait(validPodUnstructured),
			objects:               []runtime.Object{existingPod},
			ssa:                   true,
			upsertExistingObjects: true,
		},
		{
			// New objects are created normally.
			name:    "Create succeeds when object does not exist",
			resType: tokens.Type("kubernetes:core/v1:Pod"),
			inputs:  withSkipAwait(validPodUnstructured),
			objects: []runtime.Object{},
			ssa:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := &fakehost.HostClient{}
			client, disco, _, clientset := fake.NewSimpleDynamicClient(
				fake.WithObjects(tt.objects...),
			)
			resources, err := openapi.GetResourceSchemasForClient(disco)
			require.NoError(t, err)

			// The fake client can't handle server-side apply patches,
			// so intercept them and return the input as-is.
			if tt.ssa && tt.expectError == "" {
				clientset.PrependReactor("patch", "*",
					func(action kubetesting.Action) (bool, runtime.Object, error) {
						patchAction := action.(kubetesting.PatchAction)
						obj := &unstructured.Unstructured{}
						if err := yaml.Unmarshal(patchAction.GetPatch(), &obj.Object); err != nil {
							return true, nil, err
						}
						obj.SetResourceVersion("1")
						gvr := schema.GroupVersionResource{
							Group:    action.GetResource().Group,
							Version:  action.GetResource().Version,
							Resource: action.GetResource().Resource,
						}
						_ = clientset.Tracker().Create(gvr, obj, action.GetNamespace())
						return true, obj, nil
					},
				)
			}

			urn := resource.NewURN(
				tokens.QName("teststack"),
				tokens.PackageName("testproj"),
				tokens.Type(""),
				tt.resType,
				"testresource",
			)
			config := CreateConfig{
				ProviderConfig: ProviderConfig{
					Context:               context.Background(),
					Host:                  host,
					URN:                   urn,
					FieldManager:          "test",
					ClusterVersion:        testServerVersion,
					ClientSet:             client,
					DedupLogger:           logging.NewLogger(context.Background(), host, urn),
					Resources:             resources,
					ServerSideApply:       tt.ssa,
					UpsertExistingObjects: tt.upsertExistingObjects,
					awaiters:              map[string]awaitSpec{},
					Factories:             informers.NewFactories(t.Context()),
				},
				Inputs: tt.inputs,
			}

			_, err = Creation(config)
			if tt.expectError != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.expectError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestUpdate(t *testing.T) {
	type testCtx struct {
		host   *fakehost.HostClient
		config *UpdateConfig
		disco  *fake.SimpleDiscovery
		mapper *fake.SimpleRESTMapper
		client *fake.SimpleDynamicClient
	}
	type args struct {
		preview         bool
		serverSideApply bool
		resType         tokens.Type
		inputs          *unstructured.Unstructured
		oldInputs       *unstructured.Unstructured
		oldOutputs      *unstructured.Unstructured
	}
	type client struct {
		RESTMapperF    func(mapper meta.ResettableRESTMapper) meta.ResettableRESTMapper
		GenericClientF func(client dynamic.Interface) dynamic.Interface
	}

	type expectF func(t *testing.T, ctx testCtx, actual *unstructured.Unstructured, err error)

	// awaiters

	touch := func(t *testing.T, ctx testCtx) awaiter {
		return func(cac awaitConfig) (*unstructured.Unstructured, error) {
			require.False(
				t,
				metadata.SkipAwaitLogic(cac.currentOutputs),
				"Await logic should not execute when SkipWait is set",
			)

			// get the live object from the fake API Server
			require.Equal(
				t,
				cac.currentOutputs.GetNamespace(),
				cac.currentOutputs.GetNamespace(),
				"Live object should have a namespace",
			)
			require.Equal(
				t,
				cac.currentOutputs.GetName(),
				cac.currentOutputs.GetName(),
				"Live object should have a name",
			)
			gvr, err := clients.GVRForGVK(cac.clientSet.RESTMapper, cac.currentOutputs.GroupVersionKind())
			require.NoError(t, err)
			live, err := ctx.client.Tracker().Get(gvr, cac.currentOutputs.GetNamespace(), cac.currentOutputs.GetName())
			require.NoError(t, err, "Live object should exist in the API Server")
			pod, ok := live.(*unstructured.Unstructured)
			require.True(t, ok)

			// mutate the live object to simulate a observable status update.
			err = unstructured.SetNestedField(pod.Object, "Running", "status", "phase")
			require.NoError(t, err)
			err = ctx.client.Tracker().Update(gvr, live, cac.currentOutputs.GetNamespace())
			require.NoError(t, err)
			return pod, nil
		}
	}

	awaitError := func(_ *testing.T, _ /* ctx */ testCtx) awaiter {
		return func(_ awaitConfig) (*unstructured.Unstructured, error) {
			return nil, serviceUnavailableErr
		}
	}

	awaitUnexpected := func(t *testing.T, _ /* ctx */ testCtx) awaiter {
		return func(_ /* cac */ awaitConfig) (*unstructured.Unstructured, error) {
			require.Fail(t, "Unexpected call to awaiter")
			return nil, nil
		}
	}

	// expectations

	failed := func(target error) expectF {
		return func(t *testing.T, _ /* ctx */ testCtx, _ /* actual */ *unstructured.Unstructured, err error) {
			require.ErrorAs(t, err, &target)
		}
	}
	previewed := func(ns, name string) expectF {
		return func(t *testing.T, _ /* ctx */ testCtx, actual *unstructured.Unstructured, err error) {
			require.NoError(t, err)
			require.NotNil(t, actual)
			require.Equal(t, ns, actual.GetNamespace(), "Object should have the expected namespace")
			require.Equal(t, name, actual.GetName(), "Object should have the expected name")
		}
	}
	updated := func(ns, name string) expectF {
		return func(t *testing.T, ctx testCtx, actual *unstructured.Unstructured, err error) {
			require.NoError(t, err)
			require.NotNil(t, actual)
			require.Equal(t, ns, actual.GetNamespace(), "Object should have the expected namespace")
			require.Equal(t, name, actual.GetName(), "Object should have the expected name")

			gvr, err := clients.GVRForGVK(ctx.mapper, ctx.config.Inputs.GroupVersionKind())
			require.NoError(t, err)
			_, err = ctx.client.Tracker().Get(gvr, ns, name)
			require.NoError(t, err, "Live object should exist in the API Server")
		}
	}
	touched := func() expectF {
		return func(t *testing.T, _ /* ctx */ testCtx, actual *unstructured.Unstructured, err error) {
			require.NoError(t, err)
			actualPhase, ok, err := unstructured.NestedString(actual.Object, "status", "phase")
			require.NoError(t, err)
			require.True(t, ok, "Object should have a status.phase field")
			require.Equal(t, actualPhase, "Running", "Object should have status.phase of 'Running'")
		}
	}
	logged := func() expectF {
		return func(_ *testing.T, _ /* ctx */ testCtx, _ /* actual */ *unstructured.Unstructured, _ /* err */ error) {
			// FUTURE: assert that a log message was emitted to the fake host
		}
	}

	tests := []struct {
		name           string
		client         client
		args           args
		expect         []expectF
		genericEnabled bool
		awaiter        func(t *testing.T, ctx testCtx) awaiter
	}{
		{
			name: "NoMatchError",
			client: client{
				RESTMapperF: func(mapper meta.ResettableRESTMapper) meta.ResettableRESTMapper {
					// return a mapper that returns a NoMatchError until it is reset
					return FlakyRESTMapper(mapper, &meta.NoResourceMatchError{PartialResource: podGVR})
				},
			},
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  validPodUnstructured,
			},
			awaiter: touch,
			expect:  []expectF{updated("default", "foo" /* after retry */)},
		},
		{
			name: "ServiceUnavailable",
			client: client{
				RESTMapperF: func(mapper meta.ResettableRESTMapper) meta.ResettableRESTMapper {
					return FailedRESTMapper(mapper, serviceUnavailableErr)
				},
			},
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  validPodUnstructured,
			},
			expect: []expectF{failed(serviceUnavailableErr)},
		},
		{
			name: "RemovedAPI",
			args: args{
				resType: tokens.Type("kubernetes:rbac.authorization.k8s.io/v1beta1:ClusterRole"),
				inputs:  deprecatedClusterRoleUnstructured,
			},
			expect: []expectF{failed(removedAPIErr)},
		},
		{
			name: "Namespaced",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  validPodUnstructured,
			},
			awaiter: touch,
			expect:  []expectF{updated("default", "foo"), touched()},
		},
		{
			name: "NonNamespaced",
			args: args{
				resType: tokens.Type("kubernetes:rbac.authorization.k8s.io/v1:ClusterRole"),
				inputs:  validClusterRoleUnstructured,
			},
			awaiter: touch,
			expect:  []expectF{updated("", "foo"), touched()},
		},
		{
			name: "SkipAwait",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  withSkipAwait(validPodUnstructured),
			},
			awaiter: awaitUnexpected,
			expect:  []expectF{updated("default", "foo")},
		},
		// TODO: Handle this for create as well
		{
			name: "NoAwaiter",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Node"),
				inputs:  unreadyNode,
			},
			awaiter: nil,
			expect:  []expectF{updated("", "foo"), logged()},
		},
		{
			name: "GenericAwaiter",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Node"),
				inputs:  withReadyCondition(unreadyNode),
			},
			genericEnabled: true,
			expect:         []expectF{updated("", "foo"), logged()},
		},
		{
			name: "AwaitError",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  validPodUnstructured,
			},
			awaiter: awaitError,
			expect:  []expectF{failed(serviceUnavailableErr)},
		},
		{
			name:   "Preview",
			client: client{
				// FUTURE: return a client that requires dry-run mode
			},
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  validPodUnstructured,
				preview: true,
			},
			awaiter: awaitUnexpected,
			expect:  []expectF{previewed("default", "foo")},
		},
		{
			name: "WaitFor",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				inputs:  withWaitFor(validPodUnstructured),
			},
			awaiter: awaitUnexpected, // waitFor annotation takes precedence.
			expect:  []expectF{updated("default", "foo"), logged()},
		},
		// FUTURE: test server-side apply (depends on https://github.com/kubernetes/kubernetes/issues/115598)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := &fakehost.HostClient{}
			oldInputs, oldOutputs := tt.args.inputs, tt.args.inputs
			if tt.args.oldInputs != nil {
				oldInputs = tt.args.oldInputs
			}
			if tt.args.oldOutputs != nil {
				oldOutputs = tt.args.oldOutputs
				oldOutputs = oldOutputs.DeepCopy()
				oldOutputs.SetName("old-outputs-name")
			}
			if tt.genericEnabled {
				t.Setenv("PULUMI_K8S_AWAIT_ALL", "true")
			}
			client, disco, mapper, clientset := fake.NewSimpleDynamicClient(fake.WithObjects(oldOutputs))
			resources, err := openapi.GetResourceSchemasForClient(disco)
			require.NoError(t, err)

			if tt.client.GenericClientF != nil {
				client.GenericClient = tt.client.GenericClientF(client.GenericClient)
			}
			if tt.client.RESTMapperF != nil {
				client.RESTMapper = tt.client.RESTMapperF(client.RESTMapper)
			}

			urn := resource.NewURN(
				tokens.QName("teststack"),
				tokens.PackageName("testproj"),
				tokens.Type(""),
				tt.args.resType,
				"testresource",
			)
			config := UpdateConfig{
				ProviderConfig: ProviderConfig{
					Context:           context.Background(),
					Host:              host,
					URN:               urn,
					InitialAPIVersion: corev1.SchemeGroupVersion.String(),
					FieldManager:      "test",
					ClusterVersion:    testServerVersion,
					ClientSet:         client,
					DedupLogger:       logging.NewLogger(context.Background(), host, urn),
					Resources:         resources,
					ServerSideApply:   tt.args.serverSideApply,
					awaiters:          map[string]awaitSpec{},
					Factories:         informers.NewFactories(t.Context()),
				},
				OldInputs:  oldInputs,
				OldOutputs: oldOutputs,
				Inputs:     tt.args.inputs,
				Preview:    tt.args.preview,
			}
			testCtx := testCtx{
				host:   host,
				config: &config,
				disco:  disco,
				mapper: mapper,
				client: clientset,
			}
			if tt.awaiter != nil {
				id := fmt.Sprintf("%s/%s", tt.args.inputs.GetAPIVersion(), tt.args.inputs.GetKind())
				config.awaiters[id] = awaitSpec{
					await: wrap(tt.awaiter(t, testCtx)),
				}
			}
			actual, err := Update(config)
			for _, e := range tt.expect {
				e(t, testCtx, actual, err)
			}
		})
	}
}

func TestDeletion(t *testing.T) {
	type testCtx struct {
		ctx    context.Context
		cancel context.CancelFunc
		host   *fakehost.HostClient
		config *DeleteConfig
		disco  *fake.SimpleDiscovery
		mapper *fake.SimpleRESTMapper
		client *fake.SimpleDynamicClient
	}
	type args struct {
		serverSideApply bool
		resType         tokens.Type
		objects         []runtime.Object
		inputs          *unstructured.Unstructured
		outputs         *unstructured.Unstructured
		name            string
	}
	type client struct {
		RESTMapperF    func(mapper meta.ResettableRESTMapper) meta.ResettableRESTMapper
		GenericClientF func(client dynamic.Interface) dynamic.Interface
	}

	type reactionF func(t *testing.T, ctx testCtx, action kubetesting.Action) (handled bool, ret runtime.Object, err error)

	type expectF func(t *testing.T, ctx testCtx, err error)

	// reactions

	suppressDeletion := func(
		_ /* t */ *testing.T, ctx testCtx, _ /* action */ kubetesting.Action,
	) (bool, runtime.Object, error) {
		return true, ctx.config.Outputs, nil
	}

	cancelAwait := func(
		_ /* t */ *testing.T, ctx testCtx, _ /* action */ kubetesting.Action,
	) (bool, runtime.Object, error) {
		ctx.cancel()
		return false, nil, nil
	}

	// awaiters

	awaitNoop := func(_ /* t */ *testing.T, ctx testCtx) condition.Satisfier {
		return condition.NewImmediate(ctx.config.DedupLogger, ctx.config.Inputs)
	}

	awaitError := func(_ /* t */ *testing.T, _ /* ctx */ testCtx) condition.Satisfier {
		return condition.NewFailure(serviceUnavailableErr)
	}

	awaitUnexpected := func(_ /* t */ *testing.T, _ /* ctx */ testCtx) condition.Satisfier {
		return condition.NewFailure(fmt.Errorf("unexpected call to await"))
	}

	// expectations

	failed := func(target error) expectF {
		return func(t *testing.T, _ /* ctx */ testCtx, err error) {
			require.ErrorAs(t, err, &target)
		}
	}

	succeeded := func() expectF {
		return func(t *testing.T, _ /* ctx */ testCtx, err error) {
			require.NoError(t, err)
		}
	}
	deleted := func(ns, name string) expectF {
		return func(t *testing.T, ctx testCtx, _ error) {
			gvr, err := clients.GVRForGVK(ctx.mapper, ctx.config.Inputs.GroupVersionKind())
			require.NoError(t, err)
			_, err = ctx.client.Tracker().Get(gvr, ns, name)
			require.Truef(t, apierrors.IsNotFound(err), "expected notfound, got an object")
		}
	}

	tests := []struct {
		name      string
		client    client
		args      args
		expect    []expectF
		reaction  []reactionF
		watcher   *watch.RaceFreeFakeWatcher
		condition func(*testing.T, testCtx) condition.Satisfier
	}{
		{
			name: "ServiceUnavailable",
			client: client{
				RESTMapperF: func(mapper meta.ResettableRESTMapper) meta.ResettableRESTMapper {
					return FailedRESTMapper(mapper, serviceUnavailableErr)
				},
			},
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				name:    "foo",
				objects: []runtime.Object{validPodUnstructured},
				inputs:  validPodUnstructured,
				outputs: validPodUnstructured,
			},
			expect: []expectF{failed(serviceUnavailableErr)},
		},
		{
			name: "Namespaced",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				name:    "foo",
				objects: []runtime.Object{validPodUnstructured},
				inputs:  validPodUnstructured,
				outputs: validPodUnstructured,
			},
			condition: awaitNoop,
			expect:    []expectF{succeeded(), deleted("default", "foo")},
		},
		{
			name: "NonNamespaced",
			args: args{
				resType: tokens.Type("kubernetes:rbac.authorization.k8s.io/v1:ClusterRole"),
				name:    "foo",
				objects: []runtime.Object{validClusterRoleUnstructured},
				inputs:  validClusterRoleUnstructured,
				outputs: validClusterRoleUnstructured,
			},
			condition: awaitNoop,
			expect:    []expectF{succeeded(), deleted("default", "foo")},
		},
		{
			name: "Gone",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				name:    "foo",
				objects: []runtime.Object{ /* empty */ },
				inputs:  validPodUnstructured,
				outputs: validPodUnstructured,
			},
			condition: awaitUnexpected,
			expect:    []expectF{succeeded()},
		},
		{
			name: "SkipAwait",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				name:    "foo",
				objects: []runtime.Object{validPodUnstructured},
				inputs:  withSkipAwait(validPodUnstructured),
				outputs: validPodUnstructured,
			},
			reaction: []reactionF{
				suppressDeletion,
			}, // suppress deletion to safeguard that the built-in watcher is not used.
			expect: []expectF{succeeded()},
		},
		{
			name: "AwaitError",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				name:    "foo",
				objects: []runtime.Object{validPodUnstructured},
				inputs:  validPodUnstructured,
				outputs: validPodUnstructured,
			},
			condition: awaitError,
			expect:    []expectF{failed(serviceUnavailableErr)},
		},
		{
			name: "Deleted",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				name:    "foo",
				objects: []runtime.Object{validPodUnstructured},
				inputs:  validPodUnstructured,
				outputs: validPodUnstructured,
			},
			condition: awaitNoop,
			expect:    []expectF{succeeded(), deleted("default", "foo")},
		},
		{
			name: "Cancel",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				name:    "foo",
				objects: []runtime.Object{validPodUnstructured},
				inputs:  validPodUnstructured,
				outputs: validPodUnstructured,
			},
			reaction: []reactionF{cancelAwait, suppressDeletion},
			expect:   []expectF{failed(&cancellationError{})},
		},
		{
			name: "CancelWithRecovery",
			args: args{
				resType: tokens.Type("kubernetes:core/v1:Pod"),
				name:    "foo",
				objects: []runtime.Object{validPodUnstructured},
				inputs:  validPodUnstructured,
				outputs: validPodUnstructured,
			},
			reaction:  []reactionF{cancelAwait},
			condition: awaitNoop,
			expect:    []expectF{succeeded()},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt := tt
			require.NotEmpty(t, tt.name, "Test case must have a name")

			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)

			host := &fakehost.HostClient{}
			client, disco, mapper, clientset := fake.NewSimpleDynamicClient(fake.WithObjects(tt.args.objects...))
			resources, err := openapi.GetResourceSchemasForClient(disco)
			require.NoError(t, err)

			if tt.client.GenericClientF != nil {
				client.GenericClient = tt.client.GenericClientF(client.GenericClient)
			}
			if tt.client.RESTMapperF != nil {
				client.RESTMapper = tt.client.RESTMapperF(client.RESTMapper)
			}

			urn := resource.NewURN(
				tokens.QName("teststack"),
				tokens.PackageName("testproj"),
				tokens.Type(""),
				tt.args.resType,
				"testresource",
			)
			config := DeleteConfig{
				ProviderConfig: ProviderConfig{
					Context:           ctx,
					Host:              host,
					URN:               urn,
					InitialAPIVersion: corev1.SchemeGroupVersion.String(),
					FieldManager:      "test",
					ClusterVersion:    testServerVersion,
					ClientSet:         client,
					DedupLogger:       logging.NewLogger(context.Background(), host, urn),
					Resources:         resources,
					ServerSideApply:   tt.args.serverSideApply,
					awaiters:          map[string]awaitSpec{},
					Factories:         informers.NewFactories(t.Context()),
				},
				Inputs:  tt.args.inputs,
				Outputs: tt.args.outputs,
				Name:    tt.args.name,
			}
			testCtx := testCtx{
				ctx:    ctx,
				cancel: cancel,
				host:   host,
				config: &config,
				disco:  disco,
				mapper: mapper,
				client: clientset,
			}
			for i := len(tt.reaction) - 1; i >= 0; i-- {
				reaction := tt.reaction[i]
				clientset.PrependReactor(
					"*",
					"*",
					func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
						return reaction(t, testCtx, action)
					},
				)
			}
			if tt.watcher != nil {
				clientset.PrependWatchReactor(
					"*",
					func(_ kubetesting.Action) (handled bool, ret watch.Interface, err error) {
						return true, tt.watcher, nil
					},
				)
			}
			if tt.condition != nil {
				config.condition = tt.condition(t, testCtx)
			}
			err = Deletion(config)
			for _, e := range tt.expect {
				e(t, testCtx, err)
			}
		})
	}
}

func TestPatchForce(t *testing.T) {
	t.Parallel()

	makeInputs := func(annotations map[string]string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetAnnotations(annotations)
		return obj
	}
	makeLive := func(managers []metav1.ManagedFieldsEntry) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetManagedFields(managers)
		return obj
	}

	tests := []struct {
		name             string
		inputs           *unstructured.Unstructured
		live             *unstructured.Unstructured
		enablePatchForce bool
		preview          bool
		want             bool
	}{
		{
			name:   "default is false",
			inputs: makeInputs(nil),
			live:   makeLive([]metav1.ManagedFieldsEntry{{Manager: "other", Operation: metav1.ManagedFieldsOperationApply}}),
			want:   false,
		},
		{
			name:   "annotation true",
			inputs: makeInputs(map[string]string{"pulumi.com/patchForce": "true"}),
			live:   makeLive([]metav1.ManagedFieldsEntry{{Manager: "other", Operation: metav1.ManagedFieldsOperationApply}}),
			want:   true,
		},
		{
			name:   "enablePatchForce config",
			inputs: makeInputs(nil),
			live: makeLive([]metav1.ManagedFieldsEntry{
				{Manager: "other", Operation: metav1.ManagedFieldsOperationApply},
			}),
			enablePatchForce: true,
			want:             true,
		},
		{
			name:   "annotation takes precedence over config",
			inputs: makeInputs(map[string]string{"pulumi.com/patchForce": "true"}),
			live: makeLive([]metav1.ManagedFieldsEntry{
				{Manager: "other", Operation: metav1.ManagedFieldsOperationApply},
			}),
			enablePatchForce: false,
			want:             true,
		},
		{
			name:    "preview with no live object",
			inputs:  makeInputs(nil),
			live:    nil,
			preview: true,
			want:    true,
		},
		{
			name:   "live object with no managed fields",
			inputs: makeInputs(nil),
			live:   makeLive(nil),
			want:   true,
		},
		{
			name:   "preview with CSA field manager",
			inputs: makeInputs(nil),
			live: makeLive([]metav1.ManagedFieldsEntry{
				{Manager: "pulumi-kubernetes", Operation: metav1.ManagedFieldsOperationUpdate},
			}),
			preview: true,
			want:    true,
		},
		{
			name:   "preview with non-pulumi field manager",
			inputs: makeInputs(nil),
			live: makeLive([]metav1.ManagedFieldsEntry{
				{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationUpdate},
			}),
			preview: true,
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := patchForce(tt.inputs, tt.live, tt.enablePatchForce, tt.preview)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestAwaitSSAConflictResolvedByEnablePatchForce(t *testing.T) {
	// Verify that enablePatchForce on the provider config resolves SSA conflicts.
	// Without enablePatchForce, a conflict error is returned. With it, the conflict is forced through.
	client, _, _, clientset := fake.NewSimpleDynamicClient()

	pod := validPodUnstructured.DeepCopy()
	pod.SetNamespace("default")
	// Skip await so the test doesn't hang waiting for readiness.
	annotations := pod.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations["pulumi.com/skipAwait"] = "true"
	pod.SetAnnotations(annotations)

	urn := resource.NewURN(
		tokens.QName("teststack"),
		tokens.PackageName("testproj"),
		tokens.Type(""),
		tokens.Type(""),
		"testresource",
	)

	// First, verify that without enablePatchForce, a conflict is returned.
	pconfig := ProviderConfig{
		Context:               context.Background(),
		Host:                  &fakehost.HostClient{},
		URN:                   urn,
		FieldManager:          "test",
		ClientSet:             client,
		DedupLogger:           logging.NewLogger(context.Background(), &fakehost.HostClient{}, urn),
		ServerSideApply:       true,
		EnablePatchForce:      false,
		UpsertExistingObjects: true, // Use server-side apply path; this test is about SSA conflicts.
		Factories:             informers.NewFactories(t.Context()),
	}
	clientset.PrependReactor("patch", "pods", func(_ kubetesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewApplyConflict(nil, "conflict")
	})
	_, err := Creation(CreateConfig{
		ProviderConfig: pconfig,
		Inputs:         pod,
	})
	assert.Error(t, err, "expected conflict error without enablePatchForce")

	// Now, enable patchForce. The reactor simulates the server accepting the forced apply.
	clientset.ReactionChain = clientset.ReactionChain[:0] // Clear reactors.
	clientset.PrependReactor("patch", "pods", func(_ kubetesting.Action) (bool, runtime.Object, error) {
		applied := pod.DeepCopy()
		applied.SetResourceVersion("1")
		return true, applied, nil
	})

	pconfig.EnablePatchForce = true
	_, err = Creation(CreateConfig{
		ProviderConfig: pconfig,
		Inputs:         pod,
	})
	assert.NoError(t, err, "expected no error with enablePatchForce")
}

func TestAwaitSSAConflict(t *testing.T) {
	client, _, _, clientset := fake.NewSimpleDynamicClient()

	pod := validPodUnstructured.DeepCopy()
	pod.SetNamespace("default")

	urn := resource.NewURN(
		tokens.QName("teststack"),
		tokens.PackageName("testproj"),
		tokens.Type(""),
		tokens.Type(""),
		"testresource",
	)
	pconfig := ProviderConfig{
		Context:               context.Background(),
		Host:                  &fakehost.HostClient{},
		URN:                   urn,
		FieldManager:          "test",
		ClientSet:             client,
		ServerSideApply:       true,
		UpsertExistingObjects: true, // Use server-side apply path; this test is about SSA conflicts.
		Factories:             informers.NewFactories(t.Context()),
	}
	config := CreateConfig{
		ProviderConfig: pconfig,
		Inputs:         pod,
	}

	// Intercept the SSA and respond with a conflict error.
	clientset.PrependReactor("patch", "pods", func(_ kubetesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewApplyConflict(nil, "conflict")
	})

	wantErr := "\nThe resource managed by field manager \"test\" had an apply conflict:"

	// Attempt to create the pod with SSA.
	_, err := Creation(config)
	assert.ErrorContains(t, err, wantErr)

	// We need a valid pod in our Tracker to avoid the Fake's 404.
	err = clientset.Tracker().Add(pod)
	require.NoError(t, err)

	// Attempt to update the pod with SSA.
	_, err = Update(UpdateConfig{
		ProviderConfig: pconfig,
		OldOutputs:     pod,
		Inputs:         pod,
	})
	assert.ErrorContains(t, err, wantErr)
}

func Test_Watcher_Interface_Cancel(t *testing.T) {
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// Cancel should occur before `WatchUntil` because predicate always returns false.
	obj, err := watcher.ForObject(cancelCtx, &mockResourceInterface{}, "").
		WatchUntil(func(_ *unstructured.Unstructured) bool { return false }, 1*time.Minute)
	assert.Nil(t, obj) // Canceled before events seen for the object.

	_, isPartialErr := err.(PartialError)
	assert.True(t, isPartialErr, "Cancelled watcher should emit `await.PartialError`")
	assert.Equal(t, "Resource operation was cancelled for ''", err.Error())
}

func Test_Watcher_Interface_Timeout(t *testing.T) {
	// Timeout because the `WatchUntil` predicate always returns false.
	obj, err := watcher.ForObject(context.Background(), &mockResourceInterface{}, "").
		WatchUntil(func(_ *unstructured.Unstructured) bool { return false }, 1*time.Second)
	assert.NotNil(t, obj)

	_, isPartialErr := err.(PartialError)
	assert.True(t, isPartialErr, "Timed out watcher should emit `await.PartialError`")
	assert.Equal(t, "Timeout occurred polling for ''", err.Error())
}

func TestAwaiterInterfaceTimeout(t *testing.T) {
	awaiter, err := internal.NewAwaiter(internal.WithCondition(condition.NewNever(nil)))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	obj, err := awaiter.Await(ctx)
	assert.Nil(t, obj) // Canceled before events seen for the object.

	_, isPartialErr := err.(PartialError)
	assert.True(t, isPartialErr, "Timed out watcher should emit `await.PartialError`")
}

// TestCreation_AwaiterReturnsNilObject is a regression test for
// https://github.com/pulumi/pulumi-kubernetes/issues/4396: Creation must
// return a non-nil object even when the awaiter never observed the resource.
func TestCreation_AwaiterReturnsNilObject(t *testing.T) {
	secretWithoutData := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]any{
				"name":      "my-secret",
				"namespace": "default",
			},
			"type": "kubernetes.io/service-account-token",
		},
	}

	host := &fakehost.HostClient{}
	client, disco, _, _ := fake.NewSimpleDynamicClient()
	resources, err := openapi.GetResourceSchemasForClient(disco)
	require.NoError(t, err)

	urn := resource.NewURN(
		tokens.QName("teststack"),
		tokens.PackageName("testproj"),
		tokens.Type(""),
		tokens.Type("kubernetes:core/v1:Secret"),
		"testresource",
	)

	// Simulate the awaiter never observing the object (poll returned nil).
	awaitNilObject := func(_ awaitConfig) (*unstructured.Unstructured, error) {
		return nil, fmt.Errorf("service account does not exist")
	}

	config := CreateConfig{
		ProviderConfig: ProviderConfig{
			Context:           context.Background(),
			Host:              host,
			URN:               urn,
			InitialAPIVersion: corev1.SchemeGroupVersion.String(),
			FieldManager:      "test",
			ClusterVersion:    testServerVersion,
			ClientSet:         client,
			DedupLogger:       logging.NewLogger(context.Background(), host, urn),
			Resources:         resources,
			awaiters: map[string]awaitSpec{
				"v1/Secret": {await: wrap(awaitNilObject)},
			},
			Factories: informers.NewFactories(t.Context()),
		},
		Inputs: secretWithoutData,
	}

	outputs, awaitErr := Creation(config)

	assert.NotNil(t, outputs, "Creation should return the API-created object even when the awaiter returns nil")

	partialErr, isPartialErr := awaitErr.(PartialError)
	assert.True(t, isPartialErr, "await error should be a PartialError")

	if isPartialErr && partialErr.Object() != nil {
		assert.Equal(t, "my-secret", partialErr.Object().GetName())
	}
}

// --------------------------------------------------------------------------

// Helpers

// --------------------------------------------------------------------------

func withSkipAwait(obj *unstructured.Unstructured) *unstructured.Unstructured {
	objCopy := obj.DeepCopy()
	objCopy.SetAnnotations(map[string]string{
		"pulumi.com/skipAwait": "true",
	})
	return objCopy
}

func withWaitFor(obj *unstructured.Unstructured) *unstructured.Unstructured {
	objCopy := obj.DeepCopy()
	objCopy.SetAnnotations(map[string]string{
		"pulumi.com/waitFor": "jsonpath={.metadata}", // Succeeds immediately.
	})
	return objCopy
}

func withGenerateName(obj *unstructured.Unstructured) *unstructured.Unstructured {
	objCopy := obj.DeepCopy()
	objCopy.SetGenerateName(fmt.Sprintf("%s-", obj.GetName()))
	objCopy.SetName("")
	return objCopy
}

func withReadyCondition(obj *unstructured.Unstructured) *unstructured.Unstructured {
	objCopy := obj.DeepCopy()
	objCopy.Object["status"] = map[string]any{
		"conditions": []any{map[string]any{
			"type":   "Ready",
			"status": "True",
		}},
		"phase": "Running",
	}
	return objCopy
}

// --------------------------------------------------------------------------

// Mock implementations of Kubernetes client stuff.

// --------------------------------------------------------------------------

type mockResourceInterface struct{}

var _ dynamic.ResourceInterface = (*mockResourceInterface)(nil)

func (mri *mockResourceInterface) Create(
	_ /* ctx */ context.Context,
	_ /* obj */ *unstructured.Unstructured,
	_ /* options */ metav1.CreateOptions,
	_ /* subresources */ ...string,
) (*unstructured.Unstructured, error) {
	panic("Create not implemented")
}

func (mri *mockResourceInterface) Update(
	_ /* ctx */ context.Context,
	_ /* obj */ *unstructured.Unstructured,
	_ /* options */ metav1.UpdateOptions,
	_ /* subresources */ ...string,
) (*unstructured.Unstructured, error) {
	panic("Update not implemented")
}

func (mri *mockResourceInterface) UpdateStatus(
	_ /* ctx */ context.Context, _ /* obj */ *unstructured.Unstructured, _ /* options */ metav1.UpdateOptions,
) (*unstructured.Unstructured, error) {
	panic("UpdateStatus not implemented")
}

func (mri *mockResourceInterface) Delete(
	_ /* ctx */ context.Context,
	_ string,
	_ metav1.DeleteOptions,
	_ ...string,
) error {
	panic("Delete not implemented")
}

func (mri *mockResourceInterface) DeleteCollection(
	_ /* ctx */ context.Context, _ /* deleteOptions */ metav1.DeleteOptions, _ /* listOptions */ metav1.ListOptions,
) error {
	panic("DeleteCollection not implemented")
}

func (mri *mockResourceInterface) Get(
	_ /* ctx */ context.Context, _ /* name */ string, _ /* options */ metav1.GetOptions, _ /* subresources */ ...string,
) (*unstructured.Unstructured, error) {
	return &unstructured.Unstructured{Object: map[string]any{}}, nil
}

func (mri *mockResourceInterface) List(
	_ /* ctx */ context.Context,
	_ metav1.ListOptions,
) (*unstructured.UnstructuredList, error) {
	panic("List not implemented")
}

func (mri *mockResourceInterface) Watch(
	_ /* ctx */ context.Context, _ /* opts */ metav1.ListOptions,
) (watch.Interface, error) {
	panic("Watch not implemented")
}

func (mri *mockResourceInterface) Patch(
	_ /* ctx */ context.Context,
	_ string,
	_ types.PatchType,
	_ []byte,
	_ metav1.PatchOptions,
	_ ...string,
) (*unstructured.Unstructured, error) {
	panic("Patch not implemented")
}

func (mri *mockResourceInterface) Apply(
	_ /* ctx */ context.Context,
	_ string,
	_ /* obj */ *unstructured.Unstructured,
	_ /* options */ metav1.ApplyOptions,
	_ /* subresources */ ...string,
) (*unstructured.Unstructured, error) {
	panic("Apply not implemented")
}

func (mri *mockResourceInterface) ApplyStatus(
	_ /* ctx */ context.Context,
	_ /* name */ string,
	_ /* obj */ *unstructured.Unstructured,
	_ /* options */ metav1.ApplyOptions,
) (*unstructured.Unstructured, error) {
	panic("ApplyStatus not implemented")
}

func FlakyRESTMapper(
	mapper meta.ResettableRESTMapper,
	resettable error,
	extraErrors ...error,
) *fake.StubResettableRESTMapper {
	return &fake.StubResettableRESTMapper{
		ResettableRESTMapper: mapper,
		ResetF: func() {
			resettable = nil
			mapper.Reset()
		},
		RESTMappingF: func(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
			if resettable != nil {
				return nil, resettable
			}
			if len(extraErrors) == 0 {
				return mapper.RESTMapping(gk, versions...)
			}
			var e error
			e, extraErrors = extraErrors[0], extraErrors[1:]
			return nil, e
		},
	}
}

func FailedRESTMapper(mapper meta.ResettableRESTMapper, err error) *fake.StubResettableRESTMapper {
	return &fake.StubResettableRESTMapper{
		ResettableRESTMapper: mapper,
		RESTMappingF: func(_ /* gk */ schema.GroupKind, _ /* versions */ ...string) (*meta.RESTMapping, error) {
			return nil, err
		},
	}
}

func fakeTypeConverter(t *testing.T) managedfields.TypeConverter {
	t.Helper()

	openapi, err := fake.LoadOpenAPISchema()
	require.NoError(t, err)

	swagger := spec.Swagger{}
	raw, err := openapi.YAMLValue("")
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(raw, &swagger))

	definitions := map[string]*spec.Schema{}
	for k, v := range swagger.Definitions {
		p := v
		definitions[k] = &p
	}

	tc, err := managedfields.NewTypeConverter(definitions, false)
	require.NoError(t, err)
	return tc
}

// TestSSAWithOldObjects is a regression test for
// https://github.com/pulumi/customer-support/issues/1837. An object is created
// and manipulated such that it no longer has any .metadata.managedFields, as
// is the case with things created prior to 1.18. We confirm this reproduces
// the issue and that our SSA upgrade logic handles it.
func TestSSAWithOldObjects(t *testing.T) {
	t.Parallel()

	tc := fakeTypeConverter(t)
	fm := managedfieldstest.NewTestFieldManager(tc, schema.FromAPIVersionAndKind("v1", "Service"))

	inputs := &unstructured.Unstructured{}
	in := `{
		"apiVersion": "v1",
		"kind": "Service",
		"metadata": {
			"labels": {
				"app.kubernetes.io/instance": "autoscaler",
				"app.kubernetes.io/managed-by": "pulumi",
				"app.kubernetes.io/name": "aws-cluster-autoscaler",
				"app.kubernetes.io/version": "1.28.2",
				"helm.sh/chart": "cluster-autoscaler-9.34.1"
			},
			"name": "cluster-autoscaler",
			"namespace": "kube-system"
		},
		"spec": {}
	}`
	require.NoError(t, json.Unmarshal([]byte(in), inputs))
	// We need the last-applied-config annotation in order to trigger kubectl's
	// graceful CSA->SSA upgrade path.
	last, err := inputs.MarshalJSON()
	require.NoError(t, err)
	inputs.SetAnnotations(map[string]string{
		"kubectl.kubernetes.io/last-applied-configuration": string(last),
	})

	// Create the object. As of 1.18 all objects are created with
	// managedFields -- even when using CSA.
	obj := inputs.DeepCopy()
	err = fm.Update(obj, "kubectl-create")
	require.NoError(t, err)
	require.NotEmpty(t, fm.ManagedFields())
	assert.Len(t, fm.ManagedFields(), 1)

	// However we can still disable managed fields after creating the object by
	// explicitly setting it to `[]`.
	obj = inputs.DeepCopy()
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{})
	err = fm.Update(obj, "kubectl-update")
	require.NoError(t, err)
	assert.Empty(t, fm.ManagedFields())

	// Try to update a label on the object using a naive apply.
	obj = inputs.DeepCopy()
	obj.SetLabels(map[string]string{
		"helm.sh/chart": "cluster-autoscaler-9.36.0",
	})
	// Despite having no field managers, our apply still conflicts with the
	// legacy "before-first-apply" manager.
	err = fm.Apply(obj, "pulumi-kubernetes", false)
	assert.ErrorContains(
		t,
		err,
		`Apply failed with 1 conflict: conflict with "before-first-apply" using v1: .metadata.labels.helm.sh/chart`,
	)

	// Now try again using our SSA upgrade logic -- this should succeed.
	cfg := &UpdateConfig{
		Inputs:  obj,
		Preview: false,
		ProviderConfig: ProviderConfig{
			URN: resource.NewURN(
				tokens.QName("teststack"),
				tokens.PackageName("testproj"),
				tokens.Type(""),
				"v1/Service",
				"testresource",
			),
			FieldManager:    "pulumi-kubernetes",
			ServerSideApply: true,
			Factories:       informers.NewFactories(t.Context()),
		},
	}
	_, err = ssaUpdate(cfg, obj, fieldManagerPatcher{fm})
	require.NoError(t, err)
}

func TestSSAUpdate(t *testing.T) {
	tests := []struct {
		name         string
		obj          string
		preview      bool
		wantManagers []string
	}{
		{
			name: "we take ownership of kubectl CSA",
			obj: `apiVersion: v1
kind: Namespace
metadata:
  annotations:
    kubectl.kubernetes.io/last-applied-configuration: |
      {"apiVersion":"v1","kind":"Namespace","metadata":{"annotations":{},
      "labels":{"app.kubernetes.io/instance":"flux-system","app.kubernetes.io/part-of":"flux",
      "pod-security.kubernetes.io/warn":"restricted","pod-security.kubernetes.io/warn-version":"latest"},
      "name":"flux-system"}}
  creationTimestamp: "2024-09-24T19:27:32Z"
  labels:
    app.kubernetes.io/instance: flux-system
    app.kubernetes.io/part-of: flux
    kubernetes.io/metadata.name: flux-system
    pod-security.kubernetes.io/warn: restricted
    pod-security.kubernetes.io/warn-version: latest
  managedFields:
  - apiVersion: v1
    fieldsType: FieldsV1
    fieldsV1:
      f:metadata:
        f:annotations:
          .: {}
          f:kubectl.kubernetes.io/last-applied-configuration: {}
        f:labels:
          .: {}
          f:app.kubernetes.io/instance: {}
          f:app.kubernetes.io/part-of: {}
          f:kubernetes.io/metadata.name: {}
          f:pod-security.kubernetes.io/warn: {}
          f:pod-security.kubernetes.io/warn-version: {}
    manager: kubectl-client-side-apply
    operation: Update
    time: "2024-09-24T19:27:32Z"
  name: flux-system
  resourceVersion: "138234"
  uid: c14c35d8-ae5d-4f53-8391-791d47efe337
spec:
  finalizers:
  - kubernetes
status:
  phase: Active`,
			preview:      false,
			wantManagers: []string{"pulumi-kubernetes"},
		},
		{
			name: "we take ownership of kubectl SSA",
			obj: `apiVersion: v1
kind: Namespace
metadata:
  annotations:
    kubectl.kubernetes.io/last-applied-configuration: |
      {"apiVersion":"v1","kind":"Namespace","metadata":{"annotations":{},
      "labels":{"app.kubernetes.io/instance":"flux-system","app.kubernetes.io/part-of":"flux",
      "pod-security.kubernetes.io/warn":"restricted","pod-security.kubernetes.io/warn-version":"latest"},
      "name":"flux-system"}}
  creationTimestamp: "2024-09-24T19:27:32Z"
  labels:
    app.kubernetes.io/instance: flux-system
    app.kubernetes.io/part-of: flux
    kubernetes.io/metadata.name: flux-system
    pod-security.kubernetes.io/warn: restricted
    pod-security.kubernetes.io/warn-version: latest
  managedFields:
  - apiVersion: v1
    fieldsType: FieldsV1
    fieldsV1:
      f:metadata:
        f:annotations:
          .: {}
          f:kubectl.kubernetes.io/last-applied-configuration: {}
        f:labels:
          .: {}
          f:app.kubernetes.io/instance: {}
          f:app.kubernetes.io/part-of: {}
          f:kubernetes.io/metadata.name: {}
          f:pod-security.kubernetes.io/warn: {}
          f:pod-security.kubernetes.io/warn-version: {}
    manager: kubectl-client-side-apply
    operation: Update
    time: "2024-09-24T19:27:32Z"
  name: flux-system
  resourceVersion: "138234"
  uid: c14c35d8-ae5d-4f53-8391-791d47efe337
spec:
  finalizers:
  - kubernetes
status:
  phase: Active`,
			preview:      false,
			wantManagers: []string{"pulumi-kubernetes"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var obj unstructured.Unstructured
			require.NoError(t, yaml.Unmarshal([]byte(tt.obj), &obj))

			typed, err := scheme.Scheme.New(obj.GroupVersionKind())
			require.NoError(t, err)

			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, typed))

			// client, _, _, _ := fake.NewSimpleDynamicClient(fake.WithObjects(typed))
			//
			client := kfake.NewClientset(typed)
			c := client.CoreV1().Namespaces()

			inputs := obj.DeepCopy()
			inputs.SetLabels(nil)
			inputs.SetManagedFields(nil)
			cfg := &UpdateConfig{
				Inputs:  inputs,
				Preview: tt.preview,
				ProviderConfig: ProviderConfig{
					URN: resource.NewURN(
						tokens.QName("teststack"),
						tokens.PackageName("testproj"),
						tokens.Type(""),
						"v1/Service",
						"testresource",
					),
					FieldManager:    "pulumi-kubernetes",
					ServerSideApply: true,
					Factories:       informers.NewFactories(t.Context()),
				},
			}
			live, err := ssaUpdate(cfg, &obj, untypedPatcher[*corev1.Namespace]{wrapped: c})
			require.NoError(t, err)
			assert.Len(t, live.GetManagedFields(), 1)
			for idx, want := range tt.wantManagers {
				assert.Equal(t, want, live.GetManagedFields()[idx].Manager)
			}
		})
	}
}

type typedPatcher[T runtime.Object] interface {
	Patch(
		ctx context.Context,
		name string,
		pt types.PatchType,
		data []byte,
		opts metav1.PatchOptions,
		subresources ...string,
	) (T, error)
}

type untypedPatcher[T runtime.Object] struct {
	wrapped typedPatcher[T]
}

func (p untypedPatcher[T]) Patch(
	ctx context.Context,
	name string,
	pt types.PatchType,
	data []byte,
	options metav1.PatchOptions,
	subresources ...string,
) (*unstructured.Unstructured, error) {
	typed, err := p.wrapped.Patch(ctx, name, pt, data, options, subresources...)
	if err != nil {
		return nil, err
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(typed)
	return &unstructured.Unstructured{Object: obj}, err
}

type fieldManagerPatcher struct {
	fm managedfieldstest.TestFieldManager
}

func (p fieldManagerPatcher) Patch(
	_ context.Context,
	_ string,
	pt types.PatchType,
	data []byte,
	options metav1.PatchOptions,
	_ ...string,
) (*unstructured.Unstructured, error) {
	if pt != types.ApplyPatchType {
		return nil, fmt.Errorf("fieldManagerPatcher only handles Apply")
	}

	force := false
	if options.Force != nil {
		force = *options.Force
	}

	in, err := yaml.YAMLToJSON(data)
	if err != nil {
		return nil, err
	}

	obj, _, err := unstructured.UnstructuredJSONScheme.Decode(in, nil, nil)
	if err != nil {
		return nil, err
	}

	err = p.fm.Apply(obj, options.FieldManager, force)
	if err != nil {
		return nil, err
	}

	live := p.fm.Live()
	return live.(*unstructured.Unstructured), err
}

func TestUpdateIgnoresStaleEvents(t *testing.T) {
	// This test verifies that updates correctly discard stale watch events
	// with generation < currentOutputs.generation.

	// Old deployment (generation 1, revision "1", ready)
	oldDeployment := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]any{
				"namespace":  "default",
				"name":       "test-deployment",
				"uid":        "test-uid",
				"generation": int64(1),
				"annotations": map[string]any{
					"deployment.kubernetes.io/revision": "1",
				},
			},
			"spec": map[string]any{
				"replicas": int64(1),
				"selector": map[string]any{
					"matchLabels": map[string]any{
						"app": "test",
					},
				},
				"template": map[string]any{
					"metadata": map[string]any{
						"labels": map[string]any{
							"app": "test",
						},
					},
					"spec": map[string]any{
						"containers": []any{
							map[string]any{
								"name":  "nginx",
								"image": "nginx:1.0",
							},
						},
					},
				},
			},
			"status": map[string]any{
				"observedGeneration": int64(1),
				"replicas":           int64(1),
				"updatedReplicas":    int64(1),
				"readyReplicas":      int64(1),
				"availableReplicas":  int64(1),
				"conditions": []any{
					map[string]any{
						"type":   "Available",
						"status": "True",
					},
				},
			},
		},
	}

	// Set up fake client with oldDeployment pre-loaded
	client, disco, _, clientset := fake.NewSimpleDynamicClient(fake.WithObjects(oldDeployment))

	// Get OpenAPI resources for patch generation
	resources, err := openapi.GetResourceSchemasForClient(disco)
	require.NoError(t, err)

	// New inputs increment generation
	newInputs := oldDeployment.DeepCopy()
	containers, _, _ := unstructured.NestedSlice(newInputs.Object, "spec", "template", "spec", "containers")
	containers[0].(map[string]any)["image"] = "nginx:2.0"
	require.NoError(
		t,
		unstructured.SetNestedSlice(newInputs.Object, containers, "spec", "template", "spec", "containers"),
	)

	// Set up reactor to handle patch/update and return the patched deployment
	clientset.PrependReactor(
		"patch",
		"deployments",
		func(_ /* action */ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			// Return the newInputs with generation incremented
			patched := newInputs.DeepCopy()
			patched.SetGeneration(2)
			return true, patched, nil
		},
	)

	// Set up watch reactor to simulate the race condition where stale events are received
	var watcherStarted bool
	clientset.PrependWatchReactor(
		"deployments",
		func(_ /* action */ kubetesting.Action) (handled bool, ret watch.Interface, err error) {
			if watcherStarted {
				return false, nil, nil
			}
			watcherStarted = true

			fw := watch.NewFake()
			go func() {
				// Event 1: Cached event with OLD generation (gen 1, rev "1",
				// obsGen 1). Should be discarded.
				staleEvent := oldDeployment.DeepCopy()
				staleEvent.SetGeneration(1) // OLD generation - should be discarded
				require.NoError(t, unstructured.SetNestedField(staleEvent.Object, []any{
					map[string]any{
						"type":   "Available",
						"status": "True",
					},
				}, "status", "conditions"))
				fw.Add(staleEvent)

				time.Sleep(10 * time.Millisecond)

				// Event 2: Current/ready deployment (gen 2, rev "2", obsGen 2).
				// Should not be discarded.
				readyEvent := oldDeployment.DeepCopy()
				readyEvent.SetGeneration(2)
				readyEvent.SetAnnotations(map[string]string{
					"deployment.kubernetes.io/revision": "2",
				})
				require.NoError(
					t,
					unstructured.SetNestedField(readyEvent.Object, int64(2), "status", "observedGeneration"),
				)
				require.NoError(t, unstructured.SetNestedField(readyEvent.Object, []any{
					map[string]any{
						"type":   "Progressing",
						"status": "True",
						"reason": "NewReplicaSetAvailable",
					},
					map[string]any{
						"type":   "Available",
						"status": "True",
					},
				}, "status", "conditions"))
				fw.Add(readyEvent)
			}()
			return true, fw, nil
		},
	)

	// Set up watch reactor for ReplicaSets
	clientset.PrependWatchReactor(
		"replicasets",
		func(_ /* action */ kubetesting.Action) (handled bool, ret watch.Interface, err error) {
			fw := watch.NewFake()
			go func() {
				time.Sleep(15 * time.Millisecond)

				// Old ReplicaSet (revision "1"). If the stale event (gen 1, rev "1") is NOT discarded,
				// then the awaiter will see this old RS as ready and complete prematurely.
				oldRS := &unstructured.Unstructured{
					Object: map[string]any{
						"apiVersion": "apps/v1",
						"kind":       "ReplicaSet",
						"metadata": map[string]any{
							"namespace": "default",
							"name":      "test-deployment-old",
							"uid":       "rs-old-uid",
							"annotations": map[string]any{
								"deployment.kubernetes.io/revision": "1",
							},
							"ownerReferences": []any{
								map[string]any{
									"apiVersion": "apps/v1",
									"kind":       "Deployment",
									"name":       "test-deployment",
									"uid":        "test-uid",
									"controller": true,
								},
							},
						},
						"spec": map[string]any{
							"replicas": int64(1),
						},
						"status": map[string]any{
							"replicas":          int64(1),
							"readyReplicas":     int64(1),
							"availableReplicas": int64(1),
						},
					},
				}
				fw.Add(oldRS)

				// New ReplicaSet (revision "2").
				newRS := oldRS.DeepCopy()
				newRS.SetName("test-deployment-new")
				newRS.SetUID("rs-new-uid")
				newRS.SetAnnotations(map[string]string{
					"deployment.kubernetes.io/revision": "2",
				})
				fw.Add(newRS)
			}()
			return true, fw, nil
		},
	)

	ctx := context.Background()
	host := &fakehost.HostClient{}
	urn := resource.NewURN(
		tokens.QName("teststack"),
		tokens.PackageName("testproj"),
		tokens.Type(""),
		tokens.Type("kubernetes:apps/v1:Deployment"),
		"testresource",
	)
	result, err := Update(UpdateConfig{
		ProviderConfig: ProviderConfig{
			Context:           ctx,
			Host:              host,
			URN:               urn,
			InitialAPIVersion: "apps/v1",
			FieldManager:      "pulumi-kubernetes",
			ClientSet:         client,
			Factories:         informers.NewFactories(ctx),
			DedupLogger:       logging.NewLogger(ctx, host, urn),
			Resources:         resources,
			ServerSideApply:   true,
		},
		OldOutputs: oldDeployment,
		Inputs:     newInputs,
	})

	require.NoError(t, err)
	require.NotNil(t, result)

	// Confirm that we discarded the stale (revision 1) event.
	actualRevision := result.GetAnnotations()["deployment.kubernetes.io/revision"]
	assert.Equal(t, "2", actualRevision)
}

// TestCreationPreviewRetriesARefusedReplacement checks the preview of a create that replaces an
// existing object of the same name with server-side apply and upsertExistingObjects. The server
// validates such an apply as an update, so it can refuse a valid new object with an error that does
// not say "field is immutable". When every cause of the refusal is one that only an update meets, and a
// dry-run create under the requested name is refused only because the object exists, the preview
// retries under a generated name, where the new object is validated as a create, and the outputs keep
// what the server returned under the requested name. Any other refusal stands, such as an admission rule
// that refuses the requested name, since the apply's create meets it too, also behind an update refusal.
// A create that replaces nothing takes the existing object over, so the server's refusal of the update
// stands.
func TestCreationPreviewRetriesARefusedReplacement(t *testing.T) {
	t.Parallel()

	// The server's refusals, as Kubernetes makes them: the validation of a kind returns field errors,
	// and apierrors.NewInvalid gives each one a cause with its field, its type and its message.
	refusal := func(kind string, errs ...*field.Error) func(string) error {
		return func(name string) error {
			return apierrors.NewInvalid(schema.GroupKind{Kind: kind}, name, errs)
		}
	}
	// k8s.io/kubernetes v1.37.2 pkg/apis/core/validation/validation.go:5998 (ValidatePodUpdate), with the
	// field list and the diff shortened.
	podUpdate := field.Forbidden(field.NewPath("spec"),
		"pod updates may not change fields other than `spec.containers[*].image`,`spec.activeDeadlineSeconds`\n"+
			"  core.PodSpec{\n-\tNodeName: \"node-a\",\n+\tNodeName: \"node-b\",\n  }")
	// k8s.io/kubernetes v1.36.0 pkg/apis/apps/validation/validation.go:268 (ValidateStatefulSetUpdate). From
	// 1.37 a StatefulSet refuses such a change with "field is immutable" on the field.
	statefulSetUpdate := field.Forbidden(field.NewPath("spec"),
		"updates to statefulset spec for fields other than 'replicas', 'ordinals', 'template', 'updateStrategy', "+
			"'revisionHistoryLimit', 'persistentVolumeClaimRetentionPolicy' and 'minReadySeconds' are forbidden")
	// k8s.io/kubernetes v1.37.2 pkg/apis/core/validation/validation.go:2611
	// (ValidatePersistentVolumeClaimUpdate), with the diff shortened.
	claimUpdate := field.Forbidden(field.NewPath("spec"),
		"spec is immutable after creation except resources.requests and volumeAttributesClassName for bound claims\n"+
			"  core.PersistentVolumeClaimSpec{\n-\tStorageClassName: &\"standard\",\n+\tStorageClassName: &\"fast\",\n  }")
	invalidImage := field.Invalid(field.NewPath("spec", "containers").Index(0).Child("image"), " ",
		"must not have leading or trailing whitespace")
	// k8s.io/apiserver v0.37.2 pkg/admission/plugin/policy/validating/dispatcher.go:301-317: a
	// ValidatingAdmissionPolicy that denies a request with no reason of its own answers with the reason
	// Invalid and a cause that has only a message.
	admissionDenial := func(name string) error {
		message := "ValidatingAdmissionPolicy 'reserve-foo' with binding 'reserve-foo' denied request: " +
			"the name foo is reserved"
		err := apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, name, errors.New(message))
		err.ErrStatus.Reason = metav1.StatusReasonInvalid
		err.ErrStatus.Code = http.StatusUnprocessableEntity
		err.ErrStatus.Details.Causes = append(err.ErrStatus.Details.Causes, metav1.StatusCause{Message: message})
		return err
	}
	// onRequestedName refuses an apply under the requested name and accepts one under any other name.
	onRequestedName := func(refuse func(string) error) func(original, name string) error {
		return func(original, name string) error {
			if name == original {
				return refuse(name)
			}
			return nil
		}
	}

	tests := []struct {
		name string
		// exists puts an object of the input's name on the server before the create.
		exists bool
		// replacement marks the create as a replacement of a resource the engine holds state for.
		replacement bool
		// refuse returns the server's answer to an apply of an object of this name, or nil to accept it.
		refuse func(original, name string) error
		// denyCreate returns the server's answer to a dry-run create under the requested name. Without it
		// the fake server answers AlreadyExists when an object of the name exists.
		denyCreate  func(name string) error
		wantPatches int
		wantError   string
	}{
		{
			name:        "a replacement refused as a Pod update retries and passes",
			exists:      true,
			replacement: true,
			refuse:      onRequestedName(refusal("Pod", podUpdate)),
			wantPatches: 2,
		},
		{
			name:        "a replacement refused as a StatefulSet update retries and passes",
			exists:      true,
			replacement: true,
			refuse:      onRequestedName(refusal("StatefulSet", statefulSetUpdate)),
			wantPatches: 2,
		},
		{
			name:        "a replacement refused as a PersistentVolumeClaim update retries and passes",
			exists:      true,
			replacement: true,
			refuse:      onRequestedName(refusal("PersistentVolumeClaim", claimUpdate)),
			wantPatches: 2,
		},
		{
			name:        "an invalid new object fails after the retry",
			exists:      true,
			replacement: true,
			refuse: func(original, name string) error {
				if name == original {
					return refusal("Pod", podUpdate)(name)
				}
				return refusal("Pod", invalidImage)(name)
			},
			wantPatches: 2,
			wantError:   "must not have leading or trailing whitespace",
		},
		{
			name:        "an update refusal with a cause that a create meets too fails without a retry",
			exists:      true,
			replacement: true,
			refuse:      onRequestedName(refusal("Pod", podUpdate, invalidImage)),
			wantPatches: 1,
			wantError:   "must not have leading or trailing whitespace",
		},
		{
			name:        "an admission rule that refuses the requested name fails without a retry",
			exists:      true,
			replacement: true,
			refuse:      onRequestedName(admissionDenial),
			wantPatches: 1,
			wantError:   "the name foo is reserved",
		},
		{
			name:        "a field rule that refuses the requested name fails without a retry",
			exists:      true,
			replacement: true,
			refuse: onRequestedName(refusal("Widget",
				field.Invalid(field.NewPath("metadata", "name"), "foo", "the name foo is reserved"))),
			wantPatches: 1,
			wantError:   "the name foo is reserved",
		},
		{
			// The server checks the update before admission, so the update refusal hides the admission
			// rule; the dry-run create meets it.
			name:        "an update refusal whose create an admission rule denies fails without a retry",
			exists:      true,
			replacement: true,
			refuse:      onRequestedName(refusal("Pod", podUpdate)),
			denyCreate:  admissionDenial,
			wantPatches: 1,
			wantError:   "pod updates may not change fields other than",
		},
		{
			name:        "an immutable field whose create an admission rule denies fails without a retry",
			exists:      true,
			replacement: true,
			refuse: onRequestedName(refusal("Pod",
				field.Invalid(field.NewPath("spec", "nodeName"), "node-b", apivalidation.FieldImmutableErrorMsg))),
			denyCreate:  admissionDenial,
			wantPatches: 1,
			wantError:   apivalidation.FieldImmutableErrorMsg,
		},
		{
			name:        "an update refusal whose create a field rule on the name denies fails without a retry",
			exists:      true,
			replacement: true,
			refuse:      onRequestedName(refusal("Pod", podUpdate)),
			denyCreate: refusal("Pod",
				field.Invalid(field.NewPath("metadata", "name"), "foo", "the name foo is reserved")),
			wantPatches: 1,
			wantError:   "pod updates may not change fields other than",
		},
		{
			name:        "an update refusal whose dry-run create is not allowed fails without a retry",
			exists:      true,
			replacement: true,
			refuse:      onRequestedName(refusal("Pod", podUpdate)),
			denyCreate: func(name string) error {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, name,
					errors.New(`User "preview" cannot create resource "pods"`))
			},
			wantPatches: 1,
			wantError:   "pod updates may not change fields other than",
		},
		{
			name:        "an update refusal with no object of the name fails without a retry",
			exists:      false,
			replacement: true,
			refuse:      onRequestedName(refusal("Pod", podUpdate)),
			wantPatches: 1,
			wantError:   "pod updates may not change fields other than",
		},
		{
			name:        "a takeover refused as an update fails without a retry",
			exists:      true,
			replacement: false,
			refuse:      onRequestedName(refusal("Pod", podUpdate)),
			wantPatches: 1,
			wantError:   "pod updates may not change fields other than",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			inputs := withSkipAwait(validPodUnstructured)
			original := inputs.GetName()
			var objects []runtime.Object
			if tt.exists {
				objects = append(objects, validPodUnstructured.DeepCopy())
			}
			engine := fakehost.NewEngineServer(t)
			host := &fakehost.HostClient{Engine: engine}
			client, disco, _, clientset := fake.NewSimpleDynamicClient(fake.WithObjects(objects...))
			resources, err := openapi.GetResourceSchemasForClient(disco)
			require.NoError(t, err)

			var patched []string
			clientset.PrependReactor("patch", "*",
				func(action kubetesting.Action) (bool, runtime.Object, error) {
					patchAction := action.(kubetesting.PatchAction)
					patched = append(patched, patchAction.GetName())
					if err := tt.refuse(original, patchAction.GetName()); err != nil {
						return true, nil, err
					}
					obj := &unstructured.Unstructured{}
					if err := yaml.Unmarshal(patchAction.GetPatch(), &obj.Object); err != nil {
						return true, nil, err
					}
					obj.SetResourceVersion("7")
					return true, obj, nil
				},
			)
			// Each create is the dry-run create under the requested name that decides the retry.
			var created []string
			clientset.PrependReactor("create", "*",
				func(action kubetesting.Action) (bool, runtime.Object, error) {
					createAction := action.(kubetesting.CreateAction)
					obj, err := meta.Accessor(createAction.GetObject())
					require.NoError(t, err)
					created = append(created, obj.GetName())
					if options, ok := action.(interface{ GetCreateOptions() metav1.CreateOptions }); ok {
						assert.Equal(t, []string{metav1.DryRunAll}, options.GetCreateOptions().DryRun, "create options")
					} else {
						t.Errorf("create action %T has no options", action)
					}
					if tt.denyCreate != nil {
						return true, nil, tt.denyCreate(obj.GetName())
					}
					return false, nil, nil
				},
			)

			urn := resource.NewURN(tokens.QName("teststack"), tokens.PackageName("testproj"), tokens.Type(""),
				tokens.Type("kubernetes:core/v1:Pod"), "testresource")
			outputs, err := Creation(CreateConfig{
				ProviderConfig: ProviderConfig{
					Context:               context.Background(),
					Host:                  host,
					URN:                   urn,
					FieldManager:          "test",
					ClusterVersion:        testServerVersion,
					ClientSet:             client,
					DedupLogger:           logging.NewLogger(context.Background(), host, urn),
					Resources:             resources,
					ServerSideApply:       true,
					UpsertExistingObjects: true,
					awaiters:              map[string]awaitSpec{},
					Factories:             informers.NewFactories(t.Context()),
				},
				Inputs:      inputs,
				Preview:     true,
				Replacement: tt.replacement,
			})

			assert.Len(t, patched, tt.wantPatches, "patches: %v", patched)
			if len(patched) == 2 {
				assert.Equal(t, original, patched[0])
				assert.NotEqual(t, original, patched[1])
				// Tools that read preview logs find a repeated create by this Info text, so a change to it
				// must be deliberate.
				const retryText = "Preview creation failed due to immutable fields; retrying with name "
				var infos []string
				for _, l := range engine.Logs() {
					if l.GetSeverity() == pulumirpc.LogSeverity_INFO {
						infos = append(infos, l.GetMessage())
					}
				}
				assert.Contains(t, infos, retryText+fmt.Sprintf("%q", patched[1]))
			}
			if len(patched) == 2 || tt.denyCreate != nil {
				assert.Equal(t, []string{original}, created, "dry-run creates")
			}
			if tt.wantError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantError)
			} else {
				require.NoError(t, err)
				assert.Equal(t, original, outputs.GetName(), "outputs")
				assert.Equal(t, "7", outputs.GetResourceVersion(), "outputs")
				assert.Equal(t, original, inputs.GetName(), "inputs")
			}
		})
	}
}

// TestCreationPreviewRetryReportsTheRequestedNameOfAJob previews the replacement of a Job whose pod
// template the server refuses to change ("field is immutable"), so the preview retries under a
// generated name. The server copies a Job's name into the job-name labels of its pod template
// (k8s.io/kubernetes v1.37.2 pkg/registry/batch/job/strategy.go:216-225). The apply under the requested
// name puts the requested name there, so the preview's outputs must hold it too, with the rest of the
// server's answer.
func TestCreationPreviewRetryReportsTheRequestedNameOfAJob(t *testing.T) {
	t.Parallel()

	job := func(image string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "batch/v1",
			"kind":       "Job",
			"metadata": map[string]any{
				"name":        "migrate",
				"namespace":   "default",
				"annotations": map[string]any{"pulumi.com/skipAwait": "true"},
			},
			"spec": map[string]any{
				"template": map[string]any{
					"spec": map[string]any{
						"restartPolicy": "Never",
						"containers":    []any{map[string]any{"name": "migrate", "image": image}},
					},
				},
			},
		}}
	}
	inputs := job("busybox:2")
	client, disco, _, clientset := fake.NewSimpleDynamicClient(fake.WithObjects(job("busybox:1")))
	// The fake server's discovery has no batch group, so add jobs to it.
	disco.Resources = append(disco.Resources, &metav1.APIResourceList{
		GroupVersion: "batch/v1",
		APIResources: []metav1.APIResource{{
			Name: "jobs", SingularName: "job", Namespaced: true, Kind: "Job",
			Verbs: metav1.Verbs{"create", "delete", "get", "list", "patch", "update", "watch"},
		}},
	})
	groupResources, err := restmapper.GetAPIGroupResources(disco)
	require.NoError(t, err)
	client.RESTMapper = fake.NewSimpleRESTMapper(groupResources)
	resources, err := openapi.GetResourceSchemasForClient(disco)
	require.NoError(t, err)

	var patched []string
	clientset.PrependReactor("patch", "*",
		func(action kubetesting.Action) (bool, runtime.Object, error) {
			patchAction := action.(kubetesting.PatchAction)
			patched = append(patched, patchAction.GetName())
			if patchAction.GetName() == inputs.GetName() {
				return true, nil, apierrors.NewInvalid(schema.GroupKind{Group: "batch", Kind: "Job"},
					patchAction.GetName(), field.ErrorList{field.Invalid(field.NewPath("spec", "template"), "",
						apivalidation.FieldImmutableErrorMsg)})
			}
			obj := &unstructured.Unstructured{}
			if err := yaml.Unmarshal(patchAction.GetPatch(), &obj.Object); err != nil {
				return true, nil, err
			}
			// What the server adds to a new Job (strategy.go generateSelector).
			obj.SetUID("uid-1")
			obj.SetResourceVersion("7")
			labels := map[string]string{
				"job-name":                           obj.GetName(),
				"batch.kubernetes.io/job-name":       obj.GetName(),
				"controller-uid":                     "uid-1",
				"batch.kubernetes.io/controller-uid": "uid-1",
			}
			require.NoError(t, unstructured.SetNestedStringMap(obj.Object, labels, "spec", "template", "metadata",
				"labels"))
			require.NoError(t, unstructured.SetNestedStringMap(obj.Object,
				map[string]string{"batch.kubernetes.io/controller-uid": "uid-1"}, "spec", "selector", "matchLabels"))
			return true, obj, nil
		},
	)

	host := &fakehost.HostClient{Engine: fakehost.NewEngineServer(t)}
	urn := resource.NewURN(tokens.QName("teststack"), tokens.PackageName("testproj"), tokens.Type(""),
		tokens.Type("kubernetes:batch/v1:Job"), "migrate")
	outputs, err := Creation(CreateConfig{
		ProviderConfig: ProviderConfig{
			Context:               context.Background(),
			Host:                  host,
			URN:                   urn,
			FieldManager:          "test",
			ClusterVersion:        testServerVersion,
			ClientSet:             client,
			DedupLogger:           logging.NewLogger(context.Background(), host, urn),
			Resources:             resources,
			ServerSideApply:       true,
			UpsertExistingObjects: true,
			awaiters:              map[string]awaitSpec{},
			Factories:             informers.NewFactories(t.Context()),
		},
		Inputs:      inputs,
		Preview:     true,
		Replacement: true,
	})
	require.NoError(t, err)
	require.Len(t, patched, 2, "patches: %v", patched)
	assert.NotEqual(t, "migrate", patched[1])

	assert.Equal(t, "migrate", outputs.GetName(), "metadata.name")
	labels, _, err := unstructured.NestedStringMap(outputs.Object, "spec", "template", "metadata", "labels")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"job-name":                           "migrate",
		"batch.kubernetes.io/job-name":       "migrate",
		"controller-uid":                     "uid-1",
		"batch.kubernetes.io/controller-uid": "uid-1",
	}, labels, "pod template labels")
	selector, _, err := unstructured.NestedStringMap(outputs.Object, "spec", "selector", "matchLabels")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"batch.kubernetes.io/controller-uid": "uid-1"}, selector, "selector")
	assert.Equal(t, "7", outputs.GetResourceVersion(), "a field only the server sets")
	assert.Equal(t, "migrate", inputs.GetName(), "inputs")
}

// TestRestoreName checks that only values equal to the generated name change, at any depth.
func TestRestoreName(t *testing.T) {
	t.Parallel()

	obj := map[string]any{
		"metadata": map[string]any{"name": "webx2k9z", "labels": map[string]any{"app": "web"}},
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"job-name": "webx2k9z"}},
			"args":     []any{"webx2k9z", "webx2k9z-0", "web", int64(3)},
		},
	}
	restoreName(obj, "webx2k9z", "web")
	assert.Equal(t, map[string]any{
		"metadata": map[string]any{"name": "web", "labels": map[string]any{"app": "web"}},
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"job-name": "web"}},
			"args":     []any{"web", "webx2k9z-0", "web", int64(3)},
		},
	}, obj)
}

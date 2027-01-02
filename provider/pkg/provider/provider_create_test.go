// Copyright 2016-2026, Pulumi Corporation.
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

package provider

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	structpb "google.golang.org/protobuf/types/known/structpb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	kubetesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource/plugin"
	pulumirpc "github.com/pulumi/pulumi/sdk/v3/proto/go"

	fakeclients "github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/clients/fake"
	fakehost "github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/host/fake"
)

// TestCreate_PreviewRetriesOnlyAReplacement previews the create of a Pod whose name is taken by an
// existing Pod, with server-side apply and upsertExistingObjects, calling Check, Diff and Create as the
// engine does: for a replacement, Check with old inputs, Diff, Check again with no old inputs, then
// Create; for a new resource, Check with no old inputs, then Create. The server refuses the apply as a
// forbidden update. When the engine holds state for the resource, the create replaces it, so the
// preview retries under a generated name and passes. This holds whether Diff asked for the replacement
// or the engine forced it after an in-place diff, as replaceOnChanges does, and the Check with no old
// inputs between Diff and Create keeps it. A new resource takes the existing Pod over instead: the
// refusal is what the apply would get, so the preview fails. So does a second Create that no Check with
// old inputs came before, and a replacement that an admission rule refuses by its name, since the
// apply's create meets that rule too. A preview that retried reports the requested name, not the
// generated one, with what else the server returned, so a resource that reads the name sees the name
// the apply uses.
func TestCreate_PreviewRetriesOnlyAReplacement(t *testing.T) {
	const urn = "urn:pulumi:test::test::kubernetes:core/v1:Pod::web"
	const refusal = "pod updates may not change fields other than the allowed ones"
	const denial = "ValidatingAdmissionPolicy 'reserve-web' with binding 'reserve-web' denied request: " +
		"the name web is reserved"

	updateRefusal := func(name string) error {
		return apierrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, name,
			field.ErrorList{field.Forbidden(field.NewPath("spec"), refusal)})
	}
	// As k8s.io/apiserver v0.37.2 pkg/admission/plugin/policy/validating/dispatcher.go:301-317 makes it
	// for a ValidatingAdmissionPolicy that gives no reason: the reason Invalid, and a cause with only a
	// message.
	admissionDenial := func(name string) error {
		err := apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, name, errors.New(denial))
		err.ErrStatus.Reason = metav1.StatusReasonInvalid
		err.ErrStatus.Code = http.StatusUnprocessableEntity
		err.ErrStatus.Details.Causes = append(err.ErrStatus.Details.Causes, metav1.StatusCause{Message: denial})
		return err
	}

	pod := func(nodeName, tier string) map[string]any {
		return map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":      "web",
				"namespace": "default",
				"labels":    map[string]any{"tier": tier},
			},
			"spec": map[string]any{
				"nodeName":   nodeName,
				"containers": []any{map[string]any{"name": "web", "image": "nginx"}},
			},
		}
	}
	marshal := func(obj map[string]any) *structpb.Struct {
		pm, err := plugin.MarshalProperties(resource.NewPropertyMapFromMap(obj),
			plugin.MarshalOptions{KeepUnknowns: true, SkipNulls: false, KeepSecrets: true})
		require.NoError(t, err)
		return pm
	}

	tests := []struct {
		name string
		// olds are the inputs of the resource in the engine's state, or nil for a new resource.
		olds         map[string]any
		news         map[string]any
		wantReplaces bool
		// repeat sends the same Create again with no new Check and checks the second one.
		repeat      bool
		wantPatches int
		wantError   string
		// refuse is the server's answer to an apply under the requested name; nil is updateRefusal. An
		// apply under another name passes.
		refuse func(name string) error
	}{
		{
			name:         "a replacement that Diff asks for retries under a generated name",
			olds:         pod("node-a", "web"),
			news:         pod("node-b", "web"),
			wantReplaces: true,
			wantPatches:  2,
		},
		{
			name:         "a replacement forced after an in-place diff retries under a generated name",
			olds:         pod("node-a", "web"),
			news:         pod("node-a", "front"),
			wantReplaces: false,
			wantPatches:  2,
		},
		{
			name:        "a new resource that takes over an existing object keeps the refusal",
			news:        pod("node-b", "web"),
			wantPatches: 1,
			wantError:   refusal,
		},
		{
			name:         "a second create of a replacement without a new Check keeps the refusal",
			olds:         pod("node-a", "web"),
			news:         pod("node-b", "web"),
			wantReplaces: true,
			repeat:       true,
			wantPatches:  1,
			wantError:    refusal,
		},
		{
			name:         "a replacement that an admission rule refuses by name keeps the refusal",
			olds:         pod("node-a", "web"),
			news:         pod("node-b", "web"),
			wantReplaces: true,
			wantPatches:  1,
			wantError:    denial,
			refuse:       admissionDenial,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, err := makeKubeProvider(&fakehost.HostClient{}, "kubernetes", "v0.0.0",
				[]byte("{}"), []byte("{}"), []byte("{}"))
			require.NoError(t, err)
			existing := &unstructured.Unstructured{Object: pod("node-a", "web")}
			cs, _, _, clientset := fakeclients.NewSimpleDynamicClient(fakeclients.WithObjects(existing))
			k.clientSet = cs
			k.serverSideApplyMode = true
			k.upsertExistingObjects = true

			refuse := tt.refuse
			if refuse == nil {
				refuse = updateRefusal
			}
			var patched []string
			clientset.PrependReactor("patch", "*",
				func(action kubetesting.Action) (bool, runtime.Object, error) {
					patchAction := action.(kubetesting.PatchAction)
					patched = append(patched, patchAction.GetName())
					if patchAction.GetName() == existing.GetName() {
						return true, nil, refuse(patchAction.GetName())
					}
					obj := &unstructured.Unstructured{}
					if err := yaml.Unmarshal(patchAction.GetPatch(), &obj.Object); err != nil {
						return true, nil, err
					}
					obj.SetResourceVersion("7")
					return true, obj, nil
				},
			)

			check := &pulumirpc.CheckRequest{Urn: urn, News: marshal(tt.news)}
			if tt.olds != nil {
				check.Olds = marshal(tt.olds)
			}
			checked, err := k.Check(context.Background(), check)
			require.NoError(t, err)
			require.Empty(t, checked.GetFailures())

			if tt.olds != nil {
				olds := maps.Clone(tt.olds)
				olds["__inputs"] = tt.olds
				resp, err := k.Diff(context.Background(), &pulumirpc.DiffRequest{
					Urn:  urn,
					Id:   "default/web",
					Olds: marshal(olds),
					News: checked.GetInputs(),
				})
				require.NoError(t, err)
				assert.Equal(t, tt.wantReplaces, len(resp.GetReplaces()) > 0,
					"replaces: %v", resp.GetReplaces())

				// Each case with olds is a replacement: Diff asked for it, or the engine forces it. The engine
				// then calls Check again, with no old inputs, to compute the new resource's defaults, and
				// creates from that (pulumi v3.281.0 pkg/resource/deploy/step_generator.go:2120-2140).
				checked, err = k.Check(context.Background(), &pulumirpc.CheckRequest{Urn: urn, News: marshal(tt.news)})
				require.NoError(t, err)
				require.Empty(t, checked.GetFailures())
			}

			var created *pulumirpc.CreateResponse
			create := func() error {
				var err error
				created, err = k.Create(context.Background(), &pulumirpc.CreateRequest{
					Urn:        urn,
					Properties: checked.GetInputs(),
					Preview:    true,
				})
				return err
			}
			err = create()
			if tt.repeat {
				patched = nil
				err = create()
			}

			assert.Len(t, patched, tt.wantPatches, "patches: %v", patched)
			if len(patched) == 2 {
				assert.Equal(t, existing.GetName(), patched[0])
				assert.NotEqual(t, existing.GetName(), patched[1])
			}
			if tt.wantError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantError)
			} else {
				require.NoError(t, err)
				outputs, err := plugin.UnmarshalProperties(created.GetProperties(),
					plugin.MarshalOptions{KeepUnknowns: true, SkipNulls: false, KeepSecrets: true})
				require.NoError(t, err)
				metadata := outputs["metadata"].ObjectValue()
				assert.Equal(t, "web", metadata["name"].StringValue(), "the name a dependent reads")
				assert.Equal(t, "7", metadata["resourceVersion"].StringValue(), "a field only the server sets")
				inputs := outputs["__inputs"].ObjectValue()["metadata"].ObjectValue()
				assert.Equal(t, "web", inputs["name"].StringValue(), "the name in the saved inputs")
			}
		})
	}
}

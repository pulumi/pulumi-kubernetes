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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	structpb "google.golang.org/protobuf/types/known/structpb"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource/plugin"
	pulumirpc "github.com/pulumi/pulumi/sdk/v3/proto/go"

	fakeclients "github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/clients/fake"
)

func TestDiff_UnchangedPatchResourceReportsNoChanges(t *testing.T) {
	daemonSet := func(containers ...any) map[string]any {
		return map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "DaemonSet",
			"metadata":   map[string]any{"name": "aws-node", "namespace": "kube-system"},
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": containers,
			}}},
		}
	}
	envVar := func(name, value string) any {
		return map[string]any{"name": name, "value": value}
	}

	// The managed container is second and its managed entry is last, which is the arrangement
	// positional matching gets wrong.
	declared := daemonSet(map[string]any{
		"name": "aws-node",
		"env":  []any{envVar("ENI_CONFIG_LABEL_DEF", "topology.kubernetes.io/zone")},
	})
	observed := daemonSet(
		map[string]any{"name": "aws-vpc-cni-init"},
		map[string]any{"name": "aws-node", "env": []any{
			envVar("ADDITIONAL_ENI_TAGS", "{}"),
			envVar("ENI_CONFIG_LABEL_DEF", "topology.kubernetes.io/zone"),
		}},
	)
	observed["__inputs"] = declared

	marshal := func(obj map[string]any) *structpb.Struct {
		pm, err := plugin.MarshalProperties(resource.NewPropertyMapFromMap(obj),
			plugin.MarshalOptions{KeepUnknowns: true, SkipNulls: false, KeepSecrets: true})
		require.NoError(t, err)
		return pm
	}

	k, err := makeKubeProvider(nil, "kubernetes", "v0.0.0", []byte("{}"), []byte("{}"), []byte("{}"))
	require.NoError(t, err)
	cs, _, _, _ := fakeclients.NewSimpleDynamicClient()
	k.clientSet = cs

	resp, err := k.Diff(context.Background(), &pulumirpc.DiffRequest{
		Urn:  "urn:pulumi:test::test::kubernetes:apps/v1:DaemonSet::aws-node",
		Id:   "kube-system/aws-node",
		Olds: marshal(observed),
		News: marshal(declared),
	})
	require.NoError(t, err)
	assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, resp.GetChanges(),
		"detailed diff: %v", resp.GetDetailedDiff())
}

func TestDiff_IgnoreChangesCoversKeysWithHyphens(t *testing.T) {
	job := func(labels, requests map[string]any) map[string]any {
		return map[string]any{
			"apiVersion": "batch/v1",
			"kind":       "Job",
			"metadata":   map[string]any{"name": "job", "namespace": "default"},
			"spec": map[string]any{"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{
					"restartPolicy": "Never",
					"containers": []any{map[string]any{
						"name":      "main",
						"image":     "busybox",
						"resources": map[string]any{"requests": requests},
					}},
				},
			}},
		}
	}
	labels := map[string]any{"app": "job"}
	requests := map[string]any{"cpu": "10m"}
	withKey := func(m map[string]any, k, v string) map[string]any {
		out := map[string]any{k: v}
		for key, value := range m {
			out[key] = value
		}
		return out
	}

	tests := []struct {
		name          string
		liveLabels    map[string]any
		liveRequests  map[string]any
		ignoreChanges []string
		wantChanges   pulumirpc.DiffResponse_DiffChanges
		wantReplaces  []string
	}{
		{
			name:          "hyphenated label under an ignored path",
			liveLabels:    withKey(labels, "controller-uid", "6b7e3ae4"),
			liveRequests:  requests,
			ignoreChanges: []string{"spec"},
			wantChanges:   pulumirpc.DiffResponse_DIFF_NONE,
		},
		{
			name:          "hyphenated resource name under an ignored path",
			liveLabels:    labels,
			liveRequests:  withKey(requests, "ephemeral-storage", "1Gi"),
			ignoreChanges: []string{"spec"},
			wantChanges:   pulumirpc.DiffResponse_DIFF_NONE,
		},
		{
			name:          "hyphenated key as the ignored path",
			liveLabels:    labels,
			liveRequests:  withKey(requests, "ephemeral-storage", "1Gi"),
			ignoreChanges: []string{"spec.template.spec.containers[0].resources.requests.ephemeral-storage"},
			wantChanges:   pulumirpc.DiffResponse_DIFF_NONE,
		},
		{
			name:          "simple key under an ignored path",
			liveLabels:    labels,
			liveRequests:  withKey(requests, "memory", "64Mi"),
			ignoreChanges: []string{"spec"},
			wantChanges:   pulumirpc.DiffResponse_DIFF_NONE,
		},
		{
			name:          "hyphenated label outside the ignored paths",
			liveLabels:    withKey(labels, "controller-uid", "6b7e3ae4"),
			liveRequests:  requests,
			ignoreChanges: []string{"spec.template.spec"},
			wantChanges:   pulumirpc.DiffResponse_DIFF_SOME,
			wantReplaces:  []string{"spec.template.metadata.labels.controller-uid"},
		},
	}

	marshal := func(t *testing.T, obj map[string]any) *structpb.Struct {
		pm, err := plugin.MarshalProperties(resource.NewPropertyMapFromMap(obj),
			plugin.MarshalOptions{KeepUnknowns: true, SkipNulls: false, KeepSecrets: true})
		require.NoError(t, err)
		return pm
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			declared := job(labels, requests)
			// With ignoreChanges, Update records the live value of an ignored path as an old input.
			observed := job(tt.liveLabels, tt.liveRequests)
			observed["__inputs"] = job(tt.liveLabels, tt.liveRequests)

			k, err := makeKubeProvider(nil, "kubernetes", "v0.0.0", []byte("{}"), []byte("{}"), []byte("{}"))
			require.NoError(t, err)
			cs, _, _, _ := fakeclients.NewSimpleDynamicClient()
			k.clientSet = cs

			resp, err := k.Diff(context.Background(), &pulumirpc.DiffRequest{
				Urn:           "urn:pulumi:test::test::kubernetes:batch/v1:Job::job",
				Id:            "default/job",
				Olds:          marshal(t, observed),
				News:          marshal(t, declared),
				IgnoreChanges: tt.ignoreChanges,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.wantChanges, resp.GetChanges(), "detailed diff: %v", resp.GetDetailedDiff())
			assert.ElementsMatch(t, tt.wantReplaces, resp.GetReplaces())
		})
	}
}

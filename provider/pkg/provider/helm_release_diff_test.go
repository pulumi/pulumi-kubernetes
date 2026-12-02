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
)

// A Helm value that is null in both the old and the new inputs, inside an array element that changed for
// another reason. The patch replaces the whole array, so the diff walks every key of the element, and the
// unchanged null key must not trip the assertion in addPatchValueToDiff.
func TestHelmReleaseDiff_NullValueInChangedArrayElement(t *testing.T) {
	oldValues := hostsValues(resource.NewNullProperty(), []string{})
	newValues := hostsValues(resource.NewNullProperty(), []string{"workspaces"})

	var resp *pulumirpc.DiffResponse
	require.NotPanics(t, func() {
		var err error
		resp, err = diffHelmReleaseValues(t, oldValues, newValues)
		require.NoError(t, err)
	})

	assert.Equal(t, pulumirpc.DiffResponse_DIFF_SOME, resp.GetChanges())
	assert.Contains(t, resp.GetDetailedDiff(), "values.hosts[0].enabledFeatures[0]")
	assert.NotContains(t, resp.GetDetailedDiff(), "values.hosts[0].apiBaseUrl")
}

// The same change with a non-null value in place of the null diffs fine.
func TestHelmReleaseDiff_NonNullValueInChangedArrayElement(t *testing.T) {
	oldValues := hostsValues(resource.NewStringProperty(""), []string{})
	newValues := hostsValues(resource.NewStringProperty(""), []string{"workspaces"})

	resp, err := diffHelmReleaseValues(t, oldValues, newValues)

	require.NoError(t, err)
	assert.Equal(t, pulumirpc.DiffResponse_DIFF_SOME, resp.GetChanges())
	assert.Contains(t, resp.GetDetailedDiff(), "values.hosts[0].enabledFeatures[0]")
}

func hostsValues(apiBaseURL resource.PropertyValue, enabledFeatures []string) resource.PropertyValue {
	features := make([]resource.PropertyValue, 0, len(enabledFeatures))
	for _, f := range enabledFeatures {
		features = append(features, resource.NewStringProperty(f))
	}
	return resource.NewObjectProperty(resource.PropertyMap{
		"hosts": resource.NewArrayProperty([]resource.PropertyValue{
			resource.NewObjectProperty(resource.PropertyMap{
				"apiBaseUrl":      apiBaseURL,
				"enabledFeatures": resource.NewArrayProperty(features),
			}),
		}),
	})
}

// diffHelmReleaseValues diffs a release whose previous deployment used oldValues against new inputs using
// newValues, marshalled over the wire as the engine sends them (nulls kept).
func diffHelmReleaseValues(
	t *testing.T, oldValues, newValues resource.PropertyValue,
) (*pulumirpc.DiffResponse, error) {
	t.Helper()

	release := func(values resource.PropertyValue) resource.PropertyMap {
		return resource.PropertyMap{
			"chart":     resource.NewStringProperty("example"),
			"name":      resource.NewStringProperty("example"),
			"namespace": resource.NewStringProperty("default"),
			"values":    values,
		}
	}
	olds := release(oldValues)
	olds["__inputs"] = resource.MakeSecret(resource.NewObjectProperty(release(oldValues)))
	news := release(newValues)

	marshal := func(label string, props resource.PropertyMap) *structpb.Struct {
		s, err := plugin.MarshalProperties(props, plugin.MarshalOptions{
			Label: label, KeepUnknowns: true, KeepSecrets: true,
		})
		require.NoError(t, err)
		return s
	}

	p := &helmReleaseProvider{name: "test"}
	return p.Diff(context.Background(), &pulumirpc.DiffRequest{
		Urn:  "urn:pulumi:test::test::kubernetes:helm.sh/v3:Release::example",
		Olds: marshal("olds", olds),
		News: marshal("news", news),
	})
}

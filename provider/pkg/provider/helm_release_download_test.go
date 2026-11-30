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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDownloadChartRetriesExpiredGitHubReleaseAsset(t *testing.T) {
	const expired = "failed to fetch https://github.com/example/charts/releases/download/v1/chart.tgz : 618 jwt:expired"

	attempts := 0
	filename, err := downloadChartWithGitHubReleaseAssetRetry(func() (string, error) {
		attempts++
		if attempts < githubReleaseAssetDownloadAttempts {
			return "", errors.New(expired)
		}
		return "chart.tgz", nil
	})

	require.NoError(t, err)
	assert.Equal(t, "chart.tgz", filename)
	assert.Equal(t, githubReleaseAssetDownloadAttempts, attempts)
}

func TestDownloadChartStopsAfterExpiredGitHubReleaseAssetRetryBudget(t *testing.T) {
	const expired = "failed to fetch https://github.com/example/charts/releases/download/v1/chart.tgz : 618"

	attempts := 0
	filename, err := downloadChartWithGitHubReleaseAssetRetry(func() (string, error) {
		attempts++
		return "", errors.New(expired)
	})

	require.ErrorContains(t, err, " : 618")
	assert.Empty(t, filename)
	assert.Equal(t, githubReleaseAssetDownloadAttempts, attempts)
}

func TestDownloadChartDoesNotRetryOtherFailures(t *testing.T) {
	const notFound = "failed to fetch https://github.com/example/charts/releases/download/v1/chart.tgz : 404 Not Found"

	expected := errors.New(notFound)
	attempts := 0
	filename, err := downloadChartWithGitHubReleaseAssetRetry(func() (string, error) {
		attempts++
		return "", expected
	})

	require.ErrorIs(t, err, expected)
	assert.Empty(t, filename)
	assert.Equal(t, 1, attempts)
}

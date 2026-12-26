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
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/action"
	helmchart "helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/cli"
	"helm.sh/helm/v3/pkg/downloader"
	"helm.sh/helm/v3/pkg/getter"
)

func TestHelmHTTPGetterErrorFormatAfterRedirect(t *testing.T) {
	const (
		releaseURL = "https://github.com/example/charts/releases/download/v1/chart.tgz"
		assetURL   = "https://release-assets.githubusercontent.com/chart.tgz?token=expired"
	)

	transport := &http.Transport{}
	transport.RegisterProtocol("https", chartDownloadRoundTripper(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case releaseURL:
			return &http.Response{
				StatusCode: http.StatusFound,
				Status:     "302 Found",
				Header:     http.Header{"Location": {assetURL}},
				Body:       http.NoBody,
			}, nil
		case assetURL:
			return &http.Response{StatusCode: 618, Status: "618 jwt:expired", Body: http.NoBody}, nil
		default:
			return nil, fmt.Errorf("unexpected request to %s", req.URL)
		}
	}))

	g, err := getter.NewHTTPGetter(getter.WithTransport(transport))
	require.NoError(t, err)
	_, err = g.Get(releaseURL)
	// The retry matcher relies on Helm reporting the original URL and the final response's status.
	require.EqualError(
		t,
		err,
		"failed to fetch "+releaseURL+" : 618 jwt:expired",
		"Helm's error message for expired github releases changed; isExpiredGitHubReleaseAsset probably needs fixing",
	)
}

func TestDownloadChartWithGitHubReleaseAssetRetry(t *testing.T) {
	const (
		releaseURL   = "https://github.com/example/charts/releases/download/v1/chart.tgz"
		expiredURL   = "https://release-assets.githubusercontent.com/chart.tgz?token=expired"
		freshURL     = "https://release-assets.githubusercontent.com/chart.tgz?token=fresh"
		nonGitHubURL = "https://charts.example.com/chart.tgz"
		jwtExpired   = 618
	)

	archive, err := chartutil.Save(&helmchart.Chart{Metadata: &helmchart.Metadata{
		APIVersion: "v2",
		Name:       "chart",
		Version:    "1.0.0",
	}}, t.TempDir())
	require.NoError(t, err)
	chartBytes, err := os.ReadFile(archive)
	require.NoError(t, err)

	type step struct {
		url        string
		statusCode int
		statusText string
		location   string
	}
	redirectToExpired := step{url: releaseURL, statusCode: http.StatusFound, location: expiredURL}
	expired := step{url: expiredURL, statusCode: jwtExpired, statusText: "jwt:expired"}
	expiredWithoutReason := step{url: expiredURL, statusCode: jwtExpired}
	tests := []struct {
		name    string
		steps   []step
		wantErr string
	}{
		{
			name: "refreshes redirect on the last attempt",
			steps: []step{
				redirectToExpired, expired,
				redirectToExpired, expired,
				{url: releaseURL, statusCode: http.StatusFound, location: freshURL},
				{url: freshURL, statusCode: http.StatusOK},
			},
		},
		{
			name: "stops after three attempts even when 618 has no reason phrase",
			steps: []step{
				redirectToExpired, expiredWithoutReason,
				redirectToExpired, expiredWithoutReason,
				redirectToExpired, expiredWithoutReason,
			},
			wantErr: " : 618",
		},
		{
			name:    "does not retry a GitHub 404 whose reason phrase mentions 618",
			steps:   []step{{url: releaseURL, statusCode: http.StatusNotFound, statusText: "Not Found : 618"}},
			wantErr: " : 404 Not Found : 618",
		},
		{
			name:    "does not retry a non-GitHub 618",
			steps:   []step{{url: nonGitHubURL, statusCode: jwtExpired, statusText: "jwt:expired"}},
			wantErr: " : 618 jwt:expired",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests := 0
			transport := &http.Transport{}
			transport.RegisterProtocol("https", chartDownloadRoundTripper(func(req *http.Request) (*http.Response, error) {
				requests++
				if requests > len(tt.steps) {
					return nil, fmt.Errorf("unexpected extra request to %s", req.URL)
				}
				step := tt.steps[requests-1]
				if req.URL.String() != step.url {
					return nil, fmt.Errorf("request %d: got %s, want %s", requests, req.URL, step.url)
				}

				statusText := step.statusText
				if statusText == "" {
					statusText = http.StatusText(step.statusCode)
				}
				status := fmt.Sprint(step.statusCode)
				if statusText != "" {
					status += " " + statusText
				}
				resp := &http.Response{
					StatusCode: step.statusCode,
					Status:     status,
					Body:       http.NoBody,
				}
				if step.location != "" {
					resp.Header = http.Header{"Location": {step.location}}
				}
				if step.statusCode == http.StatusOK {
					resp.Body = io.NopCloser(bytes.NewReader(chartBytes))
				}
				return resp, nil
			}))

			cache := t.TempDir()
			dl := downloader.ChartDownloader{
				Getters:          getter.Providers{{Schemes: []string{"https"}, New: getter.NewHTTPGetter}},
				Options:          []getter.Option{getter.WithTransport(transport)},
				RepositoryConfig: filepath.Join(cache, "repositories.yaml"),
				RepositoryCache:  cache,
			}
			filename, err := downloadChartWithGitHubReleaseAssetRetry(&dl, tt.steps[0].url, "", cache)
			assert.Equal(t, len(tt.steps), requests)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Empty(t, filename)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(cache, "chart.tgz"), filename)
			downloaded, err := os.ReadFile(filename)
			require.NoError(t, err)
			assert.Equal(t, chartBytes, downloaded)
		})
	}
}

func TestLocateChartCachesPinnedVersions(t *testing.T) {
	const index = `apiVersion: v1
entries:
  chart:
  - apiVersion: v2
    name: chart
    version: 1.0.0
    urls: [chart-1.0.0.tgz]
  - apiVersion: v2
    name: chart
    version: v2.0.0
    urls: [chart-v2.0.0.tgz]
`
	archives := map[string][]byte{}
	for _, repo := range []string{"a", "b"} {
		archive, err := chartutil.Save(&helmchart.Chart{Metadata: &helmchart.Metadata{
			APIVersion:  "v2",
			Name:        "chart",
			Version:     "1.0.0",
			Description: repo,
		}}, t.TempDir())
		require.NoError(t, err)
		archives[repo], err = os.ReadFile(archive)
		require.NoError(t, err)
	}
	vArchive, err := chartutil.Save(&helmchart.Chart{Metadata: &helmchart.Metadata{
		APIVersion: "v2",
		Name:       "chart",
		Version:    "v2.0.0",
	}}, t.TempDir())
	require.NoError(t, err)
	vBytes, err := os.ReadFile(vArchive)
	require.NoError(t, err)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		repo, file, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		switch file {
		case "index.yaml":
			_, _ = w.Write([]byte(index))
		case "chart-1.0.0.tgz":
			_, _ = w.Write(archives[repo])
		case "chart-v2.0.0.tgz":
			_, _ = w.Write(vBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv("HELM_CACHE_HOME", t.TempDir())
	t.Setenv("HELM_PLUGINS", t.TempDir())
	settings := cli.New()
	settings.RepositoryCache = t.TempDir()
	settings.RepositoryConfig = filepath.Join(t.TempDir(), "repositories.yaml")

	locate := func(t *testing.T, repo, version string, verify bool) (string, int32, error) {
		t.Helper()
		before := requests.Load()
		cpo := &action.ChartPathOptions{RepoURL: srv.URL + "/" + repo, Version: version, Verify: verify}
		path, err := locateChart(cpo, nil, "chart", settings)
		return path, requests.Load() - before, err
	}

	pathA, n, err := locate(t, "a", "1.0.0", false)
	require.NoError(t, err)
	assert.Positive(t, n)

	t.Run("exact version is served from the cache", func(t *testing.T) {
		path, n, err := locate(t, "a", "1.0.0", false)
		require.NoError(t, err)
		assert.Zero(t, n)
		assert.Equal(t, pathA, path)
		assert.True(t, filepath.IsAbs(path))
	})

	t.Run("v-prefixed exact version is served from the cache", func(t *testing.T) {
		first, n, err := locate(t, "a", "v2.0.0", false)
		require.NoError(t, err)
		assert.Positive(t, n)
		second, n, err := locate(t, "a", "v2.0.0", false)
		require.NoError(t, err)
		assert.Zero(t, n)
		assert.Equal(t, first, second)
	})

	t.Run("version range is not cached", func(t *testing.T) {
		_, n, err := locate(t, "a", "^1.0.0", false)
		require.NoError(t, err)
		assert.Positive(t, n)
	})

	t.Run("same chart from another repo gets its own entry", func(t *testing.T) {
		pathB, _, err := locate(t, "b", "1.0.0", false)
		require.NoError(t, err)
		assert.NotEqual(t, pathA, pathB)
		for path, repo := range map[string]string{pathA: "a", pathB: "b"} {
			c, err := loader.Load(path)
			require.NoError(t, err)
			assert.Equal(t, repo, c.Metadata.Description)
		}
	})

	t.Run("verify bypasses the cache", func(t *testing.T) {
		_, n, _ := locate(t, "a", "1.0.0", true)
		assert.Positive(t, n)
	})
}

type chartDownloadRoundTripper func(*http.Request) (*http.Response, error)

func (f chartDownloadRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	helmchart "helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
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

type chartDownloadRoundTripper func(*http.Request) (*http.Response, error)

func (f chartDownloadRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

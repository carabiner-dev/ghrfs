// SPDX-FileCopyrightText: Copyright 2026 Carabiner Systems, Inc
// SPDX-License-Identifier: Apache-2.0

package ghrfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/carabiner-dev/github"
	"github.com/stretchr/testify/require"
)

// step is one scripted result returned by scriptedCaller, mimicking the GitHub
// client's caller: an HTTP error carries a non-nil response and a non-nil error,
// while a network error carries a nil response.
type step struct {
	resp *http.Response
	err  error
}

func okStep() step {
	return step{resp: &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("body"))}}
}

func httpErrStep(status int) step {
	return step{
		resp: &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))},
		err:  fmt.Errorf("HTTP Error %d sending request", status),
	}
}

func netErrStep() step {
	return step{err: errors.New("dial tcp: connection refused")}
}

type scriptedCaller struct {
	mu    sync.Mutex
	steps []step
	calls int
}

func (s *scriptedCaller) RequestWithContext(_ context.Context, _, _ string, _ io.Reader) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls >= len(s.steps) {
		return nil, errors.New("unexpected extra call")
	}
	st := s.steps[s.calls]
	s.calls++
	return st.resp, st.err
}

func TestGetWithRetry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		retries    uint
		steps      []step
		wantCalls  int
		wantErr    bool
		wantStatus int
	}{
		{"success-first-try", 3, []step{okStep()}, 1, false, http.StatusOK},
		{"retries-5xx-then-succeeds", 3, []step{httpErrStep(http.StatusServiceUnavailable), okStep()}, 2, false, http.StatusOK},
		{"retries-429-then-succeeds", 3, []step{httpErrStep(http.StatusTooManyRequests), okStep()}, 2, false, http.StatusOK},
		{"retries-network-error", 3, []step{netErrStep(), okStep()}, 2, false, http.StatusOK},
		{"no-retry-on-404", 3, []step{httpErrStep(http.StatusNotFound)}, 1, true, 0},
		{"exhausts-retries", 2, []step{httpErrStep(500), httpErrStep(500), httpErrStep(500)}, 3, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := &scriptedCaller{steps: tc.steps}
			client, err := github.NewClient(github.WithCaller(caller))
			require.NoError(t, err)

			rfs := &ReleaseFileSystem{
				Options:   Options{Retries: tc.retries},
				retryWait: time.Millisecond, // keep the test fast
			}
			resp, err := rfs.getWithRetry(context.Background(), client, "https://example.com/x", nil)

			require.Equal(t, tc.wantCalls, caller.calls)
			if tc.wantErr {
				require.Error(t, err)
				require.Nil(t, resp)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantStatus, resp.StatusCode)
			require.NoError(t, resp.Body.Close())
		})
	}
}

// assetCaller answers the requests for a release's assets, recording
// what was asked and what was accepted.
type assetCaller struct {
	mu    sync.Mutex
	asked []string
}

func (a *assetCaller) RequestWithContext(ctx context.Context, method, endpoint string, body io.Reader) (*http.Response, error) {
	return a.RequestWithHeaders(ctx, method, endpoint, nil, body)
}

func (a *assetCaller) RequestWithHeaders(_ context.Context, _, endpoint string, headers http.Header, _ io.Reader) (*http.Response, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, endpoint+" accept="+headers.Get("Accept"))
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("the sbom"))}, nil
}

// With a token an asset is read from the API, accepting its bytes: the
// address a browser downloads from is closed to a token when the
// repository is private. Without one it is read from the browser's
// address, which the API's rate limit does not count. An asset whose data
// has one address is read from that one.
func TestOpenRemoteFileChoosesTheAddress(t *testing.T) {
	const (
		sbomName   = "sbom.spdx.json"
		oldName    = "old.json"
		apiOnly    = "api-only.json"
		apiURL     = "https://api.github.com/repos/acme/widgets/releases/assets/42"
		apiOnlyURL = "https://api.github.com/repos/acme/widgets/releases/assets/43"
		browserURL = "https://api.github.com/acme/widgets/releases/download/v1/sbom.spdx.json"
		oldURL     = "https://api.github.com/acme/widgets/releases/download/v1/old.json"
		octets     = " accept=application/octet-stream"
	)
	for _, tc := range []struct {
		name  string
		token string
		want  []string
	}{
		{"with a token", "t", []string{apiURL + octets, oldURL + " accept=", apiOnlyURL + octets}},
		{"without a token", "", []string{browserURL + " accept=", oldURL + " accept=", apiOnlyURL + octets}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := &assetCaller{}
			client, err := github.NewClient(github.WithCaller(caller), github.WithToken(tc.token), github.WithTokenReader(noToken{}))
			require.NoError(t, err)
			require.Equal(t, tc.token, client.Options.Token)

			rfs := &ReleaseFileSystem{
				Options: Options{Host: githubAPIURL, Token: tc.token, NoEnvironmentToken: true},
				client:  client,
				Release: ReleaseData{
					Assets: []*AssetFile{
						{FileInfo: FileInfo{IName: sbomName, ISize: 8}, APIURL: apiURL, URL: browserURL},
						{FileInfo: FileInfo{IName: oldName, ISize: 8}, URL: oldURL},
						{FileInfo: FileInfo{IName: apiOnly, ISize: 8}, APIURL: apiOnlyURL},
					},
					fileIndex: map[string]int{sbomName: 0, oldName: 1, apiOnly: 2},
				},
			}
			for _, name := range []string{sbomName, oldName, apiOnly} {
				f, err := rfs.OpenRemoteFileWithContext(t.Context(), name)
				require.NoError(t, err)
				data, err := io.ReadAll(f)
				require.NoError(t, err)
				require.NoError(t, f.Close())
				require.Equal(t, "the sbom", string(data))
			}
			require.Equal(t, tc.want, caller.asked)

			// And the cache is filled the same way.
			rfs.Options.CachePath = t.TempDir()
			rfs.Options.ParallelDownloads = 1
			require.NoError(t, rfs.CacheReleaseWithContext(t.Context()))
			cached, err := os.ReadFile(filepath.Join(rfs.Options.CachePath, sbomName))
			require.NoError(t, err)
			require.Equal(t, "the sbom", string(cached))
		})
	}
}

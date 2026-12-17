// SPDX-FileCopyrightText: Copyright 2025 Carabiner Systems, Inc
// SPDX-License-Identifier: Apache-2.0

package ghrfs

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWithToken(t *testing.T) {
	t.Parallel()
	opts := Options{}
	require.NoError(t, WithToken("s3cr3t")(&opts))
	require.Equal(t, "s3cr3t", opts.Token)
}

// TestGetClientForURL ensures the client used to download release assets is
// configured with the token (required for private releases) and points at the
// asset host rather than the API host.
func TestGetClientForURL(t *testing.T) {
	t.Parallel()
	c, err := getClientForURL(
		"https://github.com/example/repo/releases/download/v1.0.0/asset.txt", "s3cr3t",
	)
	require.NoError(t, err)
	require.Equal(t, "s3cr3t", c.Options.Token)
	require.Equal(t, "github.com", c.Options.Host)
}

// TestEnvironmentToken proves the switch: given no token, a client takes
// the environment's unless told not to, and a token given is always used.
func TestEnvironmentToken(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "from-the-environment")

	opts := Options{}
	require.NoError(t, WithEnvironmentToken(false)(&opts))
	require.True(t, opts.NoEnvironmentToken)
	require.NoError(t, WithEnvironmentToken(true)(&opts))
	require.False(t, opts.NoEnvironmentToken)

	const (
		assetURL = "https://github.com/example/repo/releases/download/v1.0.0/asset.txt"
		given    = "given"
	)
	for _, tc := range []struct {
		name               string
		token              string
		noEnvironmentToken bool
		want               string
	}{
		{"no token, the environment's is used", "", false, "from-the-environment"},
		{"no token, and the environment's is refused", "", true, ""},
		{"a token given is used", given, false, given},
		{"a token given is used, the environment's refused", given, true, given},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := newClient(githubAPIURL, tc.token, tc.noEnvironmentToken)
			require.NoError(t, err)
			require.Equal(t, tc.want, c.Options.Token)

			c, err = clientForURL(assetURL, tc.token, tc.noEnvironmentToken)
			require.NoError(t, err)
			require.Equal(t, tc.want, c.Options.Token)
		})
	}
}

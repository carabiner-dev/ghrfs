// SPDX-FileCopyrightText: Copyright 2025 Carabiner Systems, Inc
// SPDX-License-Identifier: Apache-2.0

package ghrfs

import (
	"fmt"
	"net/url"
	"regexp"
)

type optFunc func(*Options) error

// Options is the configuration struct for the github FS
type Options struct {
	Cache             bool
	ParallelDownloads int
	Host              string
	Organization      string
	Repository        string
	CachePath         string
	// CacheMaxSize is the largest asset, in bytes, that is cached. A larger
	// one is left out of the cache and read from GitHub when it is opened.
	// Zero is no limit; New sets DefaultCacheMaxSize.
	CacheMaxSize int64
	// CacheMaxTotalSize is the most, in bytes, the cache holds of a
	// release. Assets are cached in the release's order until the next one
	// would pass it; the rest are read from GitHub when opened. Zero is no
	// limit; New sets DefaultCacheMaxTotalSize.
	CacheMaxTotalSize int64
	// CacheMaxAssets is the most assets the cache holds of a release, the
	// rest being read from GitHub when opened. Zero is no limit; New sets
	// DefaultCacheMaxAssets.
	CacheMaxAssets  int
	CacheExtensions []string
	Tag             string
	// Token is an access token used to authenticate against the GitHub API
	// and to download release assets. It is required to read from private
	// releases. When empty, the underlying GitHub client falls back to the
	// GITHUB_TOKEN environment variable, unless NoEnvironmentToken is set.
	Token string
	// NoEnvironmentToken stops the fall back to the GITHUB_TOKEN environment
	// variable: with no Token, requests are made unauthenticated. For a
	// program that reads releases for others and must never do it with a
	// token of its own that happens to be in its environment.
	NoEnvironmentToken bool
	// Retries is the number of additional attempts (with exponential backoff)
	// made when a release or asset request fails with a transient error
	// (a network error, or HTTP 429 or 5xx). Zero disables retries.
	Retries uint
}

// What New lets a cache hold unless told otherwise. A release can carry a
// thousand assets of two gigabytes each, and caching one is a download of
// all of it to local disk: the defaults keep a release nobody looked at
// first from filling it. What is left out of the cache is still read from
// GitHub when it is opened.
const (
	DefaultCacheMaxSize      int64 = 512 << 20 // an asset: 512 MiB
	DefaultCacheMaxTotalSize int64 = 2 << 30   // a release: 2 GiB
	DefaultCacheMaxAssets          = 500
)

// Default options
var defaultOptions = Options{
	Host:              githubAPIURL,
	Cache:             false,
	ParallelDownloads: 3,
	Retries:           3,
	CacheMaxSize:      DefaultCacheMaxSize,
	CacheMaxTotalSize: DefaultCacheMaxTotalSize,
	CacheMaxAssets:    DefaultCacheMaxAssets,
}

const releasePathPattern = `/([A-Za-z0-9-_\.]+)/([A-Za-z0-9-_\.]+)/releases/tag/(\S+)`

// releasePathRegex is compiled when the package loads, not on first use: the
// options of two file systems may be built at once, and a pattern compiled
// on demand was tested and assigned by both without a lock.
var releasePathRegex = regexp.MustCompile(releasePathPattern)

// FromURL intializaes thew options set from a github release URL
func FromURL(urlString string) optFunc {
	return func(o *Options) error {
		u, err := url.Parse(urlString)
		if err != nil {
			return err
		}

		pts := releasePathRegex.FindStringSubmatch(u.Path)
		if pts == nil {
			return fmt.Errorf("URL does not point to a release")
		}

		// Sset the bits from the URL
		o.Organization = pts[1]
		o.Repository = pts[2]
		o.Tag = pts[3]

		// If the host is github, then we set the github endpoint hostname
		// for the API client.
		if u.Hostname() == "github.com" {
			o.Host = githubAPIURL
		}
		return nil
	}
}

func WithHost(hostname string) optFunc {
	return func(opts *Options) error {
		opts.Host = hostname
		return nil
	}
}

// WithToken sets an explicit access token used to authenticate against the
// GitHub API and to download release assets. It is required to read from
// private releases. When left unset, the underlying GitHub client falls back
// to the GITHUB_TOKEN environment variable.
func WithToken(token string) optFunc {
	return func(opts *Options) error {
		opts.Token = token
		return nil
	}
}

// WithRetries sets how many additional attempts are made (with exponential
// backoff) when fetching release data or an asset fails with a transient error
// (a network error, or HTTP 429 or 5xx). Zero disables retries.
func WithRetries(retries uint) optFunc {
	return func(opts *Options) error {
		opts.Retries = retries
		return nil
	}
}

func WithOrganization(org string) optFunc {
	return func(opts *Options) error {
		opts.Organization = org
		return nil
	}
}

func WithRepository(repo string) optFunc {
	return func(opts *Options) error {
		opts.Repository = repo
		return nil
	}
}

func WithTag(tag string) optFunc {
	return func(opts *Options) error {
		opts.Tag = tag
		return nil
	}
}

func WithCache(useCache bool) optFunc {
	return func(opts *Options) error {
		opts.Cache = useCache
		return nil
	}
}

func WithCachePath(path string) optFunc {
	return func(opts *Options) error {
		opts.CachePath = path
		return nil
	}
}

func WithParallelDownloads(dl int) optFunc {
	return func(opts *Options) error {
		opts.ParallelDownloads = dl
		return nil
	}
}

// WithCacheMaxSize sets the largest asset, in bytes, that is cached. Zero
// is no limit.
func WithCacheMaxSize(size int64) optFunc {
	return func(opts *Options) error {
		opts.CacheMaxSize = size
		return nil
	}
}

// WithCacheMaxTotalSize sets the most, in bytes, the cache holds of a
// release. Zero is no limit.
func WithCacheMaxTotalSize(size int64) optFunc {
	return func(opts *Options) error {
		opts.CacheMaxTotalSize = size
		return nil
	}
}

// WithCacheMaxAssets sets the most assets the cache holds of a release.
// Zero is no limit.
func WithCacheMaxAssets(n int) optFunc {
	return func(opts *Options) error {
		opts.CacheMaxAssets = n
		return nil
	}
}

// WithEnvironmentToken says whether a file system given no token falls back
// to the GITHUB_TOKEN environment variable. It does unless told not to.
func WithEnvironmentToken(use bool) optFunc {
	return func(opts *Options) error {
		opts.NoEnvironmentToken = !use
		return nil
	}
}

func WithCacheExtensions(exts []string) optFunc {
	return func(opts *Options) error {
		opts.CacheExtensions = exts
		return nil
	}
}

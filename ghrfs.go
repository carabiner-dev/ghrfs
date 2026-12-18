// SPDX-FileCopyrightText: Copyright 2025 Carabiner Systems, Inc
// SPDX-License-Identifier: Apache-2.0

// Package ghrfs (short for GitHub Release File System) is an fs.FS implementation
// that reads data from a GitHub release.
//
// ghrfs can read directly from GitHub's API or cache a release locally for
// faster access with less bandwisth consumption or to support switching to
// airgapped environments.
package ghrfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/carabiner-dev/github"
	"github.com/nozzle/throttler"
)

const (
	releaseURLMask  = `repos/%s/%s/releases/tags/%s`
	githubAPIURL    = "api.github.com"
	releaseDataFile = ".release-data.json"

	// retryInitialWait is the backoff before the first retry; it doubles on
	// each subsequent attempt up to retryMaxWait.
	retryInitialWait = 500 * time.Millisecond
	retryMaxWait     = 30 * time.Second
)

func New(optFns ...optFunc) (*ReleaseFileSystem, error) {
	return NewWithContext(context.Background(), optFns...)
}

// NewWithContext is New with a context for what it does before returning:
// reading the release from GitHub and, with a cache, downloading its
// assets. When the context ends, so do they.
func NewWithContext(ctx context.Context, optFns ...optFunc) (*ReleaseFileSystem, error) {
	opts := defaultOptions
	for _, fn := range optFns {
		if err := fn(&opts); err != nil {
			return nil, err
		}
	}

	return NewWithOptionsWithContext(ctx, &opts)
}

// NewWithOptions takes an options set and return a new RFS
func NewWithOptions(opts *Options) (*ReleaseFileSystem, error) {
	return NewWithOptionsWithContext(context.Background(), opts)
}

// NewWithOptionsWithContext is NewWithOptions with a context (see
// NewWithContext).
func NewWithOptionsWithContext(ctx context.Context, opts *Options) (*ReleaseFileSystem, error) {
	c, err := newClient(opts.Host, opts.Token, opts.NoEnvironmentToken)
	if err != nil {
		return nil, err
	}

	rfs := &ReleaseFileSystem{
		Options:   *opts,
		client:    c,
		retryWait: retryInitialWait,
	}

	if err := rfs.LoadReleaseWithContext(ctx); err != nil {
		return nil, fmt.Errorf("loading release: %w", err)
	}

	return rfs, nil
}

// noToken is a token reader that has none: what a client is given so that
// it does not look for a token in the environment.
type noToken struct{}

func (noToken) ReadToken() (string, error) { return "", nil }

// newClient returns a GitHub client for a host. Given no token it falls
// back to the environment's, unless told not to.
func newClient(host, token string, noEnvironmentToken bool) (*github.Client, error) {
	if token == "" && noEnvironmentToken {
		return github.NewClient(
			github.WithHost(host),
			github.WithTokenReader(noToken{}),
		)
	}
	return github.NewClient(
		github.WithToken(token),
		github.WithHost(host),
	)
}

// Ensure RFS implements fs.FS
var (
	_ fs.FS        = (*ReleaseFileSystem)(nil)
	_ fs.StatFS    = (*ReleaseFileSystem)(nil)
	_ fs.ReadDirFS = (*ReleaseFileSystem)(nil)
)

// ReleaseFileSystem implements fs.FS by reading data a GitHub release.
type ReleaseFileSystem struct {
	Options   Options
	Release   ReleaseData
	client    *github.Client
	retryWait time.Duration

	// ownCache is the cache directory when the file system made it itself
	// (no CachePath was given): the one it removes. cleanup removes it
	// when the file system is no longer reachable and nobody called Close.
	cacheMu  sync.Mutex
	ownCache string
	cleanup  runtime.Cleanup
}

// Close removes the cache directory the file system made for itself. A
// directory the caller chose (CachePath) is the caller's and is left alone.
// What is opened afterwards is read from GitHub.
//
// Calling it is not required: a file system that is dropped has its
// directory removed when it is collected. Close removes it now.
func (rfs *ReleaseFileSystem) Close() error {
	rfs.cacheMu.Lock()
	defer rfs.cacheMu.Unlock()
	if rfs.ownCache == "" {
		return nil
	}
	rfs.cleanup.Stop()
	path := rfs.ownCache
	rfs.ownCache = ""
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("removing the cache directory: %w", err)
	}
	return nil
}

// ReleaseData captures the release information from github
type ReleaseData struct {
	ID          int64        `json:"id"`
	URL         string       `json:"url"`
	Tag         string       `json:"tag_name"`
	Draft       bool         `json:"draft"`
	PublishedAt time.Time    `json:"published_at"`
	CreatedAt   time.Time    `json:"created_at"`
	Assets      []*AssetFile `json:"assets"`
	fileIndex   map[string]int
}

// LoadRelease queries the GitHub API and loads the release data,
// optionally catching the assets
func (rfs *ReleaseFileSystem) LoadRelease() error {
	return rfs.LoadReleaseWithContext(context.Background())
}

// LoadReleaseWithContext is LoadRelease with a context for its requests.
func (rfs *ReleaseFileSystem) LoadReleaseWithContext(ctx context.Context) error {
	// Use the stock release endpoint
	releaseURL := fmt.Sprintf(
		releaseURLMask, rfs.Options.Organization, rfs.Options.Repository, rfs.Options.Tag,
	)

	// ...unless we're targeting the latest one, which is different:
	if rfs.Options.Tag == "" || rfs.Options.Tag == "latest" {
		releaseURL = fmt.Sprintf(
			"repos/%s/%s/releases/latest", rfs.Options.Organization, rfs.Options.Repository,
		)
	}

	// Call the API to get the data
	resp, err := rfs.getWithRetry(ctx, rfs.client, releaseURL, nil)
	if err != nil {
		return fmt.Errorf("loading release: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	data := ReleaseData{}
	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(&data); err != nil { //nolint:musttag
		return fmt.Errorf("unmarshaling release data: %w", err)
	}
	rfs.Release = data

	// Index files
	rfs.Release.fileIndex = map[string]int{}
	for i, f := range rfs.Release.Assets {
		if f.Name() == "" {
			continue // Not sure if this can happen
		}
		rfs.Release.fileIndex[f.Name()] = i
	}

	if rfs.Options.Cache {
		if err := rfs.CacheReleaseWithContext(ctx); err != nil {
			return fmt.Errorf("caching release: %w", err)
		}
	}

	return nil
}

func (rfs *ReleaseFileSystem) Stat(name string) (fs.FileInfo, error) {
	if name == "." || name == "/" {
		return FileInfo{
			IName:  rfs.Release.Tag,
			ISize:  0,
			Ctime:  rfs.Release.PublishedAt,
			Mtime:  rfs.Release.PublishedAt,
			IIsDir: true,
		}, nil
	}
	i, ok := rfs.Release.fileIndex[name]
	if !ok {
		return nil, fmt.Errorf("opening %q: %w", name, fs.ErrNotExist)
	}

	return rfs.Release.Assets[i], nil
}

// ReadDir implements readddir fs
func (rfs *ReleaseFileSystem) ReadDir(name string) ([]fs.DirEntry, error) {
	// The only "dir" we support is the root, which is the release itself
	if name != "." && name != "/" {
		return nil, fs.ErrNotExist
	}
	ret := []fs.DirEntry{}
	for _, f := range rfs.Release.Assets {
		ret = append(ret, f)
	}
	return ret, nil
}

// Open opens a file.
func (rfs *ReleaseFileSystem) Open(name string) (fs.File, error) {
	if name == "." {
		assets := make([]fs.DirEntry, 0, len(rfs.Release.Assets))
		for _, f := range rfs.Release.Assets {
			assets = append(assets, f)
		}
		return &ReleaseDir{
			Tag:        rfs.Release.Tag,
			Ctime:      rfs.Release.PublishedAt,
			Mtime:      rfs.Release.PublishedAt,
			AssetFiles: assets,
		}, nil
	}

	// Validate file exists
	if _, ok := rfs.Release.fileIndex[name]; !ok {
		return nil, fmt.Errorf("opening %q: %w", name, fs.ErrNotExist)
	}

	// Always create a new file handle
	if rfs.Options.Cache {
		return rfs.OpenCachedFile(name)
	}
	return rfs.OpenRemoteFile(name)
}

// OpenCachedFile returns an asset file with its data source connected to
// a local cached file
func (rfs *ReleaseFileSystem) OpenCachedFile(name string) (fs.File, error) {
	i, ok := rfs.Release.fileIndex[name]
	if !ok {
		return nil, fmt.Errorf("opening %q: %w", name, fs.ErrNotExist)
	}
	if !rfs.Options.Cache {
		return nil, fmt.Errorf("unable to open file, release is not cached")
	}

	if rfs.Options.CachePath == "" {
		return nil, fmt.Errorf("unable to open file, release cache path not set")
	}

	cachePath := filepath.Join(rfs.Options.CachePath, name)
	f, err := os.Open(cachePath)
	if err != nil {
		// If the file was not found, open the remote file
		if errors.Is(err, os.ErrNotExist) {
			return rfs.OpenRemoteFile(name)
		}
		return nil, fmt.Errorf("opening cached file: %w", err)
	}

	// Create a NEW AssetFile instance for each Open() call
	// This ensures each caller has an independent file handle
	return &AssetFile{
		DataStream: f,
		cachePath:  cachePath,
		FileInfo:   rfs.Release.Assets[i].FileInfo,
		URL:        rfs.Release.Assets[i].URL,
		APIURL:     rfs.Release.Assets[i].APIURL,
		ID:         rfs.Release.Assets[i].ID,
	}, nil
}

// getClientForURL returns a github client configured for the hostname
// of a URL. The token authenticates the request, which is required to
// download assets from private releases.
func getClientForURL(urlString, token string) (*github.Client, error) {
	return clientForURL(urlString, token, false)
}

// clientForURL is getClientForURL, told whether a missing token may be
// looked for in the environment.
func clientForURL(urlString, token string, noEnvironmentToken bool) (*github.Client, error) {
	// The download URL from the assets is not on the same host as
	// the API, so we need a new client
	u, err := url.Parse(urlString)
	if err != nil {
		return nil, fmt.Errorf("parsing asset URL: %w", err)
	}

	// Request the file using a client with the asset URL
	return newClient(u.Hostname(), token, noEnvironmentToken)
}

// getWithRetry issues an authenticated GET, retrying transient failures
// (network errors and HTTP 429 or 5xx responses) with exponential backoff up
// to Options.Retries additional attempts. Client errors (4xx other than 429)
// are returned immediately. On success the response is returned with its body
// open; the caller is responsible for closing it. Headers, when there are
// any, replace the ones the client sends by default.
func (rfs *ReleaseFileSystem) getWithRetry(ctx context.Context, client *github.Client, reqURL string, headers http.Header) (*http.Response, error) {
	wait := rfs.retryWait
	if wait <= 0 {
		wait = retryInitialWait
	}

	for attempt := uint(0); ; attempt++ {
		var resp *http.Response
		var err error
		if headers != nil {
			resp, err = client.CallWithHeaders(ctx, http.MethodGet, reqURL, headers, nil)
		} else {
			resp, err = client.Call(ctx, http.MethodGet, reqURL, nil)
		}
		if err == nil {
			return resp, nil
		}

		// A response carrying a 4xx status (other than 429) is a permanent
		// client error and must not be retried.
		if resp != nil {
			retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
			resp.Body.Close() //nolint:errcheck,gosec
			if !retryable {
				return nil, err
			}
		}

		if attempt >= rfs.Options.Retries {
			return nil, err
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		if wait < retryMaxWait {
			wait *= 2
			if wait > retryMaxWait {
				wait = retryMaxWait
			}
		}
	}
}

// OpenRemoteFile returns the asset file connected to its data stream
func (rfs *ReleaseFileSystem) OpenRemoteFile(name string) (fs.File, error) {
	return rfs.OpenRemoteFileWithContext(context.Background(), name)
}

// OpenRemoteFileWithContext is OpenRemoteFile with a context for the
// request and for reading the file: when it ends, reads fail.
func (rfs *ReleaseFileSystem) OpenRemoteFileWithContext(ctx context.Context, name string) (fs.File, error) {
	i, ok := rfs.Release.fileIndex[name]
	if !ok {
		return nil, fmt.Errorf("opening %q: %w", name, fs.ErrNotExist)
	}

	// Get the asset metadata
	asset := rfs.Release.Assets[i]

	// An asset has two addresses. The one a browser downloads from is
	// not the API's and is not held to its rate limit, which is low for
	// who has no token: it is the one read without a token, and all a
	// public repository needs. It answers a token 404 when the repository
	// is private, so with a token the asset is read from the API, which
	// answers its bytes to who accepts them and its description otherwise.
	assetURL, headers, c, err := rfs.assetRequest(asset)
	if err != nil {
		return nil, err
	}

	// Send the request to fetch the asset. The body is handed to the returned
	// AssetFile's DataStream and closed by the caller via AssetFile.Close.
	resp, err := rfs.getWithRetry(ctx, c, assetURL, headers) //nolint:bodyclose
	if err != nil {
		return nil, fmt.Errorf("requesting asset %q: %w", name, err)
	}

	// Create a NEW AssetFile instance for each Open() call
	return &AssetFile{
		DataStream: resp.Body,
		cachePath:  "", // No cache path for remote files
		FileInfo:   asset.FileInfo,
		URL:        asset.URL,
		APIURL:     asset.APIURL,
		ID:         asset.ID,
	}, nil
}

// assetRequest says how an asset is read: from where, accepting what and
// with which client. With a token it is the API's address, without one
// the browser's; an asset whose data has only one is read from that one.
func (rfs *ReleaseFileSystem) assetRequest(asset *AssetFile) (string, http.Header, *github.Client, error) {
	if asset.APIURL != "" {
		c, err := rfs.clientFor(asset.APIURL)
		if err != nil {
			return "", nil, nil, err
		}
		if c.Options.Token != "" || asset.URL == "" {
			return asset.APIURL, http.Header{"Accept": []string{"application/octet-stream"}}, c, nil
		}
	}
	if asset.URL == "" {
		return "", nil, nil, fmt.Errorf("no URL found in asset data")
	}
	c, err := rfs.clientFor(asset.URL)
	if err != nil {
		return "", nil, nil, err
	}
	return asset.URL, nil, c, nil
}

// clientFor is the client that reads a URL: the file system's own when
// the URL is on the host it talks to, a new one for any other host.
func (rfs *ReleaseFileSystem) clientFor(urlString string) (*github.Client, error) {
	if u, err := url.Parse(urlString); err == nil && rfs.client != nil && u.Hostname() == rfs.Options.Host {
		return rfs.client, nil
	}
	return clientForURL(urlString, rfs.Options.Token, rfs.Options.NoEnvironmentToken)
}

// CacheRelease downloads `ParallelDownloads` assets at a time and caches them
// in `Options.CachePath`. Each asset file's data stream is copied to a local
// file. If assets already have a DataStream defined, it is reused for copying
// and it will be closed to be replaced by the new local file when it is used.
//
// Not every asset is cached: the options leave out the ones of other
// extensions (CacheExtensions) and bound the size of one (CacheMaxSize), the
// size of all (CacheMaxTotalSize) and their number (CacheMaxAssets). An asset
// left out, or whose download failed, is read from GitHub when it is opened.
func (rfs *ReleaseFileSystem) CacheRelease() error {
	return rfs.CacheReleaseWithContext(context.Background())
}

// CacheReleaseWithContext is CacheRelease with a context for the downloads:
// when it ends they stop, and the error is the context's.
func (rfs *ReleaseFileSystem) CacheReleaseWithContext(ctx context.Context) error {
	// If there is no cache path specified, create a temporary file
	if rfs.Options.CachePath == "" {
		path, err := os.MkdirTemp("", "github-release-fs-")
		if err != nil {
			return fmt.Errorf("creating temporary cache dir: %w", err)
		}
		rfs.Options.CachePath = path
		// The directory is the file system's own: it goes when the file
		// system is closed, or dropped without being closed.
		rfs.cacheMu.Lock()
		rfs.ownCache = path
		rfs.cleanup = runtime.AddCleanup(rfs, func(dir string) {
			os.RemoveAll(dir) //nolint:errcheck,gosec // nobody is left to tell
		}, path)
		rfs.cacheMu.Unlock()
	}

	// Cache the release data into a JSON file
	if err := rfs.writeReleaseData(); err != nil {
		return err
	}

	// Now copy the file data to the local cache
	toCache := rfs.assetsToCache()
	t := throttler.New(rfs.Options.ParallelDownloads, len(toCache))
	for _, a := range toCache {
		go func() {
			t.Done(rfs.cacheAsset(ctx, a))
		}()
		t.Throttle()
	}
	rfs.Options.Cache = true

	// An asset that could not be cached is read from GitHub when it is
	// opened, so its failure is not the cache's. A context that ended is:
	// the caller asked for the work to stop.
	return ctx.Err()
}

// writeReleaseData keeps the release's data beside its cached assets.
func (rfs *ReleaseFileSystem) writeReleaseData() error {
	f, err := os.Create(filepath.Join(rfs.Options.CachePath, releaseDataFile))
	if err != nil {
		return fmt.Errorf("creating release data file: %w", err)
	}
	defer f.Close() //nolint:errcheck

	//nolint:musttag
	if err := json.NewEncoder(f).Encode(rfs.Release); err != nil {
		return fmt.Errorf("encoding release data: %w", err)
	}
	return nil
}

// assetsToCache picks the assets the cache is to hold, in the release's
// order: those of the extensions asked for and no larger than the most an
// asset may be, until their number or their size together would pass what
// the cache may hold.
func (rfs *ReleaseFileSystem) assetsToCache() []*AssetFile {
	opts := &rfs.Options
	picked := []*AssetFile{}
	var total int64
	for _, a := range rfs.Release.Assets {
		if opts.CacheMaxSize > 0 && a.Size() > opts.CacheMaxSize {
			continue
		}
		if len(opts.CacheExtensions) > 0 {
			ext := strings.TrimPrefix(filepath.Ext(a.Name()), ".")
			if ext == "" || !slices.Contains(opts.CacheExtensions, ext) {
				continue
			}
		}
		if opts.CacheMaxAssets > 0 && len(picked) >= opts.CacheMaxAssets {
			break
		}
		if opts.CacheMaxTotalSize > 0 && total+a.Size() > opts.CacheMaxTotalSize {
			continue
		}
		total += a.Size()
		picked = append(picked, a)
	}
	return picked
}

// errAssetLargerThanDeclared is the failure of an asset whose data runs past
// the size GitHub reported for it.
var errAssetLargerThanDeclared = errors.New("the asset is larger than the release says")

// cacheAsset copies one asset into the cache. It never keeps a partial
// file: an asset that failed to download, that the context cut short or
// that turns out larger than the release said (the size the limits were
// checked against) is removed, and is then read from GitHub when opened.
func (rfs *ReleaseFileSystem) cacheAsset(ctx context.Context, a *AssetFile) (err error) {
	var src fs.File = a
	if a.DataStream == nil {
		src, err = rfs.OpenRemoteFileWithContext(ctx, a.Name())
		if err != nil {
			return err
		}
	}
	defer src.Close() //nolint:errcheck

	path := filepath.Join(rfs.Options.CachePath, a.Name())
	dst, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := dst.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(path) //nolint:errcheck,gosec // best effort: the asset is read remotely
		}
	}()

	// One byte more than declared is asked for, to tell an asset that is
	// what the release says from one that keeps going.
	n, err := io.Copy(dst, io.LimitReader(&contextReader{ctx: ctx, r: src}, a.Size()+1))
	if err != nil {
		return err
	}
	if n > a.Size() {
		return fmt.Errorf("caching %q: %w", a.Name(), errAssetLargerThanDeclared)
	}
	return nil
}

// contextReader reads until its context ends.
type contextReader struct {
	ctx context.Context //nolint:containedctx // the reader lives for one copy
	r   io.Reader
}

func (c *contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

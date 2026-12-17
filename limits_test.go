// SPDX-FileCopyrightText: Copyright 2026 Carabiner Systems, Inc
// SPDX-License-Identifier: Apache-2.0

package ghrfs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	assetA     = "a.json"
	assetB     = "b.json"
	assetBig   = "big.json"
	assetC     = "c.txt"
	assetD     = "d.json"
	assetNoExt = "noext"
)

func asset(name string, declared int64, data string) *AssetFile {
	return &AssetFile{
		FileInfo:   FileInfo{IName: name, ISize: declared},
		DataStream: io.NopCloser(strings.NewReader(data)),
	}
}

func names(assets []*AssetFile) []string {
	out := make([]string, 0, len(assets))
	for _, a := range assets {
		out = append(out, a.Name())
	}
	return out
}

// The cache holds what the options let it: assets of the extensions asked
// for, no larger than the most one may be, in the release's order until
// their number or their size together would pass the limit.
func TestAssetsToCache(t *testing.T) {
	t.Parallel()
	release := ReleaseData{Assets: []*AssetFile{
		asset(assetA, 10, ""), asset(assetBig, 100, ""), asset(assetB, 10, ""),
		asset(assetC, 10, ""), asset(assetD, 10, ""), asset(assetNoExt, 10, ""),
	}}
	for _, tc := range []struct {
		name string
		opts Options
		want []string
	}{
		{"no limits", Options{}, []string{assetA, assetBig, assetB, assetC, assetD, assetNoExt}},
		{"one asset's size", Options{CacheMaxSize: 50}, []string{assetA, assetB, assetC, assetD, assetNoExt}},
		{"an asset exactly at the limit is kept", Options{CacheMaxSize: 10}, []string{assetA, assetB, assetC, assetD, assetNoExt}},
		{"extensions", Options{CacheExtensions: []string{"json"}}, []string{assetA, assetBig, assetB, assetD}},
		{"number", Options{CacheMaxAssets: 2}, []string{assetA, assetBig}},
		{"number counts what is cached", Options{CacheMaxAssets: 2, CacheMaxSize: 50}, []string{assetA, assetB}},
		// big.json does not fit in what is left; the smaller ones after it do.
		{"size together", Options{CacheMaxTotalSize: 30}, []string{assetA, assetB, assetC}},
		{"all of them", Options{CacheMaxSize: 50, CacheMaxTotalSize: 25, CacheMaxAssets: 5, CacheExtensions: []string{"json"}}, []string{assetA, assetB}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rfs := &ReleaseFileSystem{Options: tc.opts, Release: release}
			require.Equal(t, tc.want, names(rfs.assetsToCache()))
		})
	}
}

// New bounds a cache unless told otherwise; an options set built by hand
// keeps having no limits.
func TestCacheLimitDefaults(t *testing.T) {
	t.Parallel()
	require.Equal(t, DefaultCacheMaxSize, defaultOptions.CacheMaxSize)
	require.Equal(t, DefaultCacheMaxTotalSize, defaultOptions.CacheMaxTotalSize)
	require.Equal(t, DefaultCacheMaxAssets, defaultOptions.CacheMaxAssets)

	opts := defaultOptions
	require.NoError(t, WithCacheMaxSize(0)(&opts))
	require.NoError(t, WithCacheMaxTotalSize(0)(&opts))
	require.NoError(t, WithCacheMaxAssets(0)(&opts))
	require.Zero(t, opts.CacheMaxSize)
	require.Zero(t, opts.CacheMaxTotalSize)
	require.Zero(t, opts.CacheMaxAssets)
}

// An asset whose data runs past the size the release reported is not kept:
// the limits were checked against that size. The others are cached, and
// caching does not fail for it.
func TestCacheDropsAssetLargerThanDeclared(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rfs := &ReleaseFileSystem{
		Options: Options{Cache: true, CachePath: dir, ParallelDownloads: 2},
		Release: ReleaseData{Assets: []*AssetFile{
			asset("honest.json", 5, "12345"),
			asset("liar.json", 5, "123456789"),
			asset("short.json", 5, "123"),
		}},
	}
	require.NoError(t, rfs.CacheReleaseWithContext(t.Context()))
	require.FileExists(t, filepath.Join(dir, "honest.json"))
	require.NoFileExists(t, filepath.Join(dir, "liar.json"))
	// Shorter than declared is what GitHub sent: kept as it came.
	require.FileExists(t, filepath.Join(dir, "short.json"))
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }
func (failingReader) Close() error             { return nil }

// A download that fails leaves no partial file behind, and does not fail
// the cache: the asset is read from GitHub when it is opened.
func TestCacheKeepsNoPartialFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	broken := &AssetFile{FileInfo: FileInfo{IName: "broken.json", ISize: 5}, DataStream: failingReader{}}
	rfs := &ReleaseFileSystem{
		Options: Options{Cache: true, CachePath: dir, ParallelDownloads: 1},
		Release: ReleaseData{Assets: []*AssetFile{broken, asset("fine.json", 4, "fine")}},
	}
	require.NoError(t, rfs.CacheReleaseWithContext(t.Context()))
	require.NoFileExists(t, filepath.Join(dir, "broken.json"))
	require.FileExists(t, filepath.Join(dir, "fine.json"))
}

// A context that has ended stops the downloads: nothing is kept and the
// error is the context's.
func TestCacheStopsWithItsContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rfs := &ReleaseFileSystem{
		Options: Options{Cache: true, CachePath: dir, ParallelDownloads: 2},
		Release: ReleaseData{Assets: []*AssetFile{asset(assetA, 5, "12345"), asset(assetB, 5, "12345")}},
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, rfs.CacheReleaseWithContext(ctx), context.Canceled)
	require.NoFileExists(t, filepath.Join(dir, assetA))
	require.NoFileExists(t, filepath.Join(dir, assetB))
}

// The directory a file system makes for its cache is its own: Close
// removes it, any number of times. One the caller chose is left alone.
func TestCloseRemovesOwnCache(t *testing.T) {
	t.Parallel()
	rfs := &ReleaseFileSystem{
		Options: Options{Cache: true, ParallelDownloads: 1},
		Release: ReleaseData{Assets: []*AssetFile{asset(assetA, 5, "12345")}},
	}
	require.NoError(t, rfs.CacheRelease())
	dir := rfs.Options.CachePath
	require.FileExists(t, filepath.Join(dir, assetA))
	require.NoError(t, rfs.Close())
	require.NoDirExists(t, dir)
	require.NoError(t, rfs.Close())

	chosen := t.TempDir()
	mine := &ReleaseFileSystem{
		Options: Options{Cache: true, CachePath: chosen, ParallelDownloads: 1},
		Release: ReleaseData{Assets: []*AssetFile{asset(assetA, 5, "12345")}},
	}
	require.NoError(t, mine.CacheRelease())
	require.NoError(t, mine.Close())
	require.FileExists(t, filepath.Join(chosen, assetA))
}

// A file system that is dropped without being closed has its own cache
// directory removed when it is collected: nobody is required to call Close.
func TestDroppedFileSystemRemovesOwnCache(t *testing.T) {
	t.Parallel()
	dir := func() string {
		rfs := &ReleaseFileSystem{
			Options: Options{Cache: true, ParallelDownloads: 1},
			Release: ReleaseData{Assets: []*AssetFile{asset(assetA, 5, "12345")}},
		}
		require.NoError(t, rfs.CacheRelease())
		return rfs.Options.CachePath
	}()
	require.Eventually(t, func() bool {
		runtime.GC()
		_, err := os.Stat(dir)
		return errors.Is(err, os.ErrNotExist)
	}, 10*time.Second, 20*time.Millisecond, "the cache directory of a dropped file system is still there")
}

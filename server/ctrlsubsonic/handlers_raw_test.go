package ctrlsubsonic

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.senan.xyz/gonic/cache"
)

func TestCoverCacheExtMatchesEncode(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	require.NoError(t, coverCacheEncode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	_, format, err := image.DecodeConfig(&buf)
	require.NoError(t, err)
	require.Equal(t, coverCacheExt, "."+format)
}

func TestGetCoverArtSourceChanged(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.contr.coverCache = cache.New(t.TempDir(), 10)

	coverPath := filepath.Join(f.m.TmpDir(), "m-0", "artist-a", "album-ab", "cover.png")
	writeCover := func(c color.Color, encode func(io.Writer, image.Image) error, modTime time.Time) {
		img := image.NewRGBA(image.Rect(0, 0, 4, 4))
		for x := range 4 {
			for y := range 4 {
				img.Set(x, y, c)
			}
		}
		file, err := os.Create(coverPath)
		require.NoError(t, err)
		require.NoError(t, encode(file, img))
		require.NoError(t, file.Close())
		require.NoError(t, os.Chtimes(coverPath, modTime, modTime))
	}
	getCover := func(size int) color.RGBA {
		w, r := makeHTTPMock(url.Values{"id": {f.albumAB.SID().String()}, "size": {fmt.Sprint(size)}}, f.admin)
		require.Nil(t, f.contr.ServeGetCoverArt(w, r))
		img, _, err := image.Decode(w.Body)
		require.NoError(t, err)
		return color.RGBAModel.Convert(img.At(0, 0)).(color.RGBA)
	}

	writeCover(color.RGBA{R: 255, A: 255}, png.Encode, time.Now().Add(-2*time.Hour))
	for _, size := range []int{2, 600} {
		c := getCover(size)
		require.Greater(t, c.R, c.B)
	}

	entries, err := os.ReadDir(f.contr.coverCache.Path())
	require.NoError(t, err)
	for _, entry := range entries {
		cachedAt := time.Now().Add(-time.Hour)
		require.NoError(t, os.Chtimes(filepath.Join(f.contr.coverCache.Path(), entry.Name()), cachedAt, cachedAt))
	}

	jpegEncode := func(w io.Writer, img image.Image) error { return jpeg.Encode(w, img, nil) }
	writeCover(color.RGBA{B: 255, A: 255}, jpegEncode, time.Now().Add(-3*time.Hour))
	for _, size := range []int{2, 600} {
		c := getCover(size)
		require.Greater(t, c.B, c.R)
	}
}

func TestGetCoverArtCachingAndRevalidation(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.contr.coverCache = cache.New(t.TempDir(), 10)

	coverPath := filepath.Join(f.m.TmpDir(), "m-0", "artist-a", "album-ab", "cover.png")
	file, err := os.Create(coverPath)
	require.NoError(t, err)
	require.NoError(t, png.Encode(file, image.NewRGBA(image.Rect(0, 0, 4, 4))))
	require.NoError(t, file.Close())
	sourceAt := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(coverPath, sourceAt, sourceAt))

	get := func(size int, header http.Header) *httptest.ResponseRecorder {
		w, r := makeHTTPMock(url.Values{"id": {f.albumAB.SID().String()}, "size": {fmt.Sprint(size)}}, f.admin)
		maps.Copy(r.Header, header)
		require.Nil(t, f.contr.ServeGetCoverArt(w, r))
		return w
	}

	// a size larger than the source isn't upscaled, but is still cached under the requested size
	first := get(600, nil)
	require.Equal(t, http.StatusOK, first.Code)
	img, _, err := image.Decode(first.Body)
	require.NoError(t, err)
	require.Equal(t, 4, img.Bounds().Dx())

	cachePath := filepath.Join(f.contr.coverCache.Path(), f.albumAB.SID().String()+"-600"+coverCacheExt)
	entries, err := os.ReadDir(f.contr.coverCache.Path())
	require.NoError(t, err)
	require.Len(t, entries, 1, "only the cover, no temp files")
	require.Equal(t, filepath.Base(cachePath), entries[0].Name())

	etag := first.Header().Get("ETag")
	require.NotEmpty(t, etag)
	lastModified := first.Header().Get("Last-Modified")
	require.NotEmpty(t, lastModified)

	// moving the cache file's mtime, as an LRU touch does, must not change the validators
	touchedAt := time.Now().Add(time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(cachePath, touchedAt, touchedAt))

	for _, header := range []http.Header{
		{"If-None-Match": {etag}},
		{"If-Modified-Since": {lastModified}},
	} {
		notModified := get(600, header)
		require.Equal(t, http.StatusNotModified, notModified.Code)
	}
	hit := get(600, nil)
	require.Equal(t, http.StatusOK, hit.Code)
	require.Equal(t, etag, hit.Header().Get("ETag"))
	require.Equal(t, lastModified, hit.Header().Get("Last-Modified"))

	// a hit with a recent mtime is served without touching, or re-rendering, the file
	info, err := os.Stat(cachePath)
	require.NoError(t, err)
	require.Equal(t, touchedAt, info.ModTime())

	// other sizes get their own validator
	require.NotEqual(t, etag, get(2, nil).Header().Get("ETag"))
}

func TestGetCoverArtConcurrentMisses(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.contr.coverCache = cache.New(t.TempDir(), 10)

	coverPath := filepath.Join(f.m.TmpDir(), "m-0", "artist-a", "album-ab", "cover.png")
	file, err := os.Create(coverPath)
	require.NoError(t, err)
	require.NoError(t, png.Encode(file, image.NewRGBA(image.Rect(0, 0, 64, 64))))
	require.NoError(t, file.Close())
	sourceAt := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(coverPath, sourceAt, sourceAt))

	const n = 16
	var wg sync.WaitGroup
	bodies := make([][]byte, n)
	for i := range n {
		wg.Go(func() {
			w, r := makeHTTPMock(url.Values{"id": {f.albumAB.SID().String()}, "size": {"32"}}, f.admin)
			if resp := f.contr.ServeGetCoverArt(w, r); resp != nil {
				t.Errorf("unexpected response: %+v", resp.Error)
				return
			}
			bodies[i] = w.Body.Bytes()
		})
	}
	wg.Wait()

	for _, body := range bodies {
		img, _, err := image.Decode(bytes.NewReader(body))
		require.NoError(t, err)
		require.Equal(t, 32, img.Bounds().Dx())
	}

	entries, err := os.ReadDir(f.contr.coverCache.Path())
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestTouchCachedCover(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cover"+coverCacheExt)
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	stat := func() os.FileInfo {
		info, err := os.Stat(path)
		require.NoError(t, err)
		return info
	}
	now := time.Now().Truncate(time.Second)

	recent := now.Add(-coverTouchInterval / 2)
	require.NoError(t, os.Chtimes(path, recent, recent))
	touchCachedCover(path, stat(), now)
	require.Equal(t, recent, stat().ModTime())

	old := now.Add(-2 * coverTouchInterval)
	require.NoError(t, os.Chtimes(path, old, old))
	touchCachedCover(path, stat(), now)
	require.Equal(t, now, stat().ModTime())
}

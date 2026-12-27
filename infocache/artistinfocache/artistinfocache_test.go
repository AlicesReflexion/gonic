package artistinfocache

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/lastfm"
	"go.senan.xyz/gonic/lastfm/mockclient"
	"go.senan.xyz/gonic/mockfs"
)

func TestInfoCache(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()

	assert := assert.New(t)

	var artist db.Artist
	assert.NoError(m.DB().Preload("Info").Find(&artist).Error)
	assert.Greater(artist.ID, 0)
	assert.Nil(artist.Info)

	var count atomic.Int32
	lastfmClient := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			switch method := r.URL.Query().Get("method"); method {
			case "artist.getInfo":
				count.Add(1)
				w.Write(mockclient.ArtistGetInfoResponse)
			case "artist.getTopTracks":
				w.Write(mockclient.ArtistGetTopTracksResponse)
			}
		}),
		func() (apiKey string, secret string, language string, err error) {
			return "", "", "", nil
		},
	)

	cache := New(m.DB(), lastfmClient, nil)
	_, err := cache.GetOrLookup(context.Background(), artist.ID)
	require.NoError(t, err)
	_, err = cache.GetOrLookup(context.Background(), artist.ID)
	require.NoError(t, err)

	require.Equal(t, int32(1), count.Load())

	assert.NoError(m.DB().Preload("Info").Find(&artist, "id=?", artist.ID).Error)
	assert.Greater(artist.ID, 0)
	assert.NotNil(artist.Info)
	assert.Equal("Summary", artist.Info.LastFMBiography)
	assert.Equal("https://last.fm/artist-1-small.png", artist.Info.ImageURL)
}

func TestBiographyWikipediaSkipsMusicBrainzPrefix(t *testing.T) {
	t.Parallel()

	info := &db.ArtistInfo{
		MusicBrainzType:      "Group",
		MusicBrainzArea:      "London",
		MusicBrainzBeginDate: "1990",
		LastFMBiography:      `A band from London. <a href="https://en.wikipedia.org/wiki/Band">Read more on Wikipedia</a>`,
	}
	require.Equal(t, "A band from London.", Biography(info))
}

func newTestLastFM(t *testing.T, onGetInfo func()) *lastfm.Client {
	t.Helper()
	return lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			switch method := r.URL.Query().Get("method"); method {
			case "artist.getInfo":
				onGetInfo()
				w.Write(mockclient.ArtistGetInfoResponse)
			case "artist.getTopTracks":
				w.Write(mockclient.ArtistGetTopTracksResponse)
			}
		}),
		func() (apiKey string, secret string, language string, err error) {
			return "key", "secret", "", nil
		},
	)
}

func firstArtist(t *testing.T, m *mockfs.MockFS) db.Artist {
	t.Helper()
	var artist db.Artist
	require.NoError(t, m.DB().First(&artist).Error)
	require.NotZero(t, artist.ID)
	return artist
}

func TestGetCachedAndRefreshColdMissDoesNotBlock(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	artist := firstArtist(t, m)

	release := make(chan struct{})
	var releaseOnce sync.Once
	openRelease := func() { releaseOnce.Do(func() { close(release) }) }

	var calls atomic.Int32
	cache := New(m.DB(), newTestLastFM(t, func() {
		calls.Add(1)
		<-release
	}), nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- cache.Run(ctx) }()
	t.Cleanup(func() {
		openRelease()
		cancel()
		<-done
	})

	// the cold miss returns straight away, with nothing cached, while the lookup is stuck upstream
	info, err := cache.GetCachedAndRefresh(context.Background(), artist.ID)
	require.NoError(t, err)
	require.Nil(t, info)
	require.Eventually(t, func() bool { return calls.Load() == 1 }, 2*time.Second, 5*time.Millisecond)

	// a miss while the refresh is in flight doesn't schedule another
	info, err = cache.GetCachedAndRefresh(context.Background(), artist.ID)
	require.NoError(t, err)
	require.Nil(t, info)

	openRelease()
	require.Eventually(t, func() bool {
		got, err := cache.GetCachedAndRefresh(context.Background(), artist.ID)
		return err == nil && got != nil && got.LastFMBiography == "Summary"
	}, 2*time.Second, 5*time.Millisecond)
	require.Equal(t, int32(1), calls.Load())
}

func TestGetCachedAndRefreshColdMissEnqueues(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	artist := firstArtist(t, m)

	cache := New(m.DB(), nil, nil)
	for range 3 {
		info, err := cache.GetCachedAndRefresh(context.Background(), artist.ID)
		require.NoError(t, err)
		require.Nil(t, info)
	}
	require.Len(t, cache.queue, 1)
}

func TestGetCachedAndRefreshFreshHit(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	artist := firstArtist(t, m)

	require.NoError(t, m.DB().Save(&db.ArtistInfo{ID: artist.ID, LastFMBiography: "fresh"}).Error)

	cache := New(m.DB(), nil, nil)
	info, err := cache.GetCachedAndRefresh(context.Background(), artist.ID)
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Equal(t, "fresh", info.LastFMBiography)
	require.Empty(t, cache.queue)
}

func TestGetCachedAndRefreshStaleHit(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	artist := firstArtist(t, m)

	require.NoError(t, m.DB().Save(&db.ArtistInfo{ID: artist.ID, LastFMBiography: "stale"}).Error)
	staleAt := time.Now().Add(-keepFor - time.Hour)
	require.NoError(t, m.DB().Model(&db.ArtistInfo{}).Where("id=?", artist.ID).UpdateColumn("updated_at", staleAt).Error)

	var calls atomic.Int32
	cache := New(m.DB(), newTestLastFM(t, func() { calls.Add(1) }), nil)

	// the stale row is served as is, and a refresh is queued once
	for range 2 {
		info, err := cache.GetCachedAndRefresh(context.Background(), artist.ID)
		require.NoError(t, err)
		require.NotNil(t, info)
		require.Equal(t, "stale", info.LastFMBiography)
	}
	require.Len(t, cache.queue, 1)
	require.Zero(t, calls.Load())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- cache.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	require.Eventually(t, func() bool {
		got, err := cache.GetCachedAndRefresh(context.Background(), artist.ID)
		return err == nil && got != nil && got.LastFMBiography == "Summary"
	}, 2*time.Second, 5*time.Millisecond)
	require.Equal(t, int32(1), calls.Load())
}

func TestManualBiography(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	artist := firstArtist(t, m)

	const manual = "Line one <3.\n\nLine two  ."
	var onLookup func()
	cache := New(m.DB(), newTestLastFM(t, func() { onLookup() }), nil)
	lookup := func(during func()) *db.ArtistInfo {
		onLookup = during
		require.NoError(t, m.DB().Model(&db.ArtistInfo{}).UpdateColumn("updated_at", time.Unix(0, 0)).Error)
		info, err := cache.GetOrLookup(context.Background(), artist.ID)
		require.NoError(t, err)
		return info
	}
	set := func(text string) {
		require.NoError(t, SetManualBiography(m.DB(), artist.ID, text))
	}

	// nothing to hand back to Last.fm yet
	set("")
	_, err := cache.Get(context.Background(), artist.ID)
	require.Error(t, err)

	// written before the first lookup. the lookup still runs, and fills in only the rest
	set(manual)
	looked := false
	onLookup = func() { looked = true }
	info, err := cache.GetOrLookup(context.Background(), artist.ID)
	require.NoError(t, err)
	require.True(t, looked)
	require.Equal(t, manual, Biography(info))
	require.NotEmpty(t, info.ImageURL)
	info.MusicBrainzArea = "London"
	require.Equal(t, manual, Biography(info))

	// handed back to Last.fm, which is asked again without waiting for the info to expire
	set("")
	onLookup = func() {}
	info, err = cache.GetOrLookup(context.Background(), artist.ID)
	require.NoError(t, err)
	require.False(t, info.Manual)
	require.Equal(t, "Summary", Biography(info))

	// written while a lookup is running
	require.Equal(t, manual, Biography(lookup(func() { set(manual) })))
	info, err = cache.Get(context.Background(), artist.ID)
	require.NoError(t, err)
	require.True(t, info.Manual)
	require.Equal(t, manual, Biography(info))

	// and handed back while one is running
	require.Equal(t, "Summary", Biography(lookup(func() { set("") })))
}

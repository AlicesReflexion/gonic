package albuminfocache

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/lastfm"
	"go.senan.xyz/gonic/lastfm/mockclient"
	"go.senan.xyz/gonic/mockfs"
)

func firstAlbum(t *testing.T, m *mockfs.MockFS) db.Album {
	t.Helper()
	var album db.Album
	require.NoError(t, m.DB().Where("tag_title != '' AND tag_album_artist != ''").First(&album).Error)
	require.Greater(t, album.ID, 0)
	return album
}

func startWorker(t *testing.T, cache *AlbumInfoCache) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- cache.Run(ctx)
		close(done)
	}()
	require.Eventually(t, func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		return cache.running
	}, 2*time.Second, 5*time.Millisecond)
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return cancel, done
}

func TestGetCachedAndRefreshStaleServesImmediatelyAndRefreshes(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	album := firstAlbum(t, m)

	staleAt := time.Now().Add(-keepFor - time.Hour)
	seed := &db.AlbumInfo{
		ID:           album.ID,
		LastFMGenres: "old-genre",
		LastFMNotes:  "old-notes",
	}
	require.NoError(t, m.DB().Save(seed).Error)
	require.NoError(t, m.DB().Model(&db.AlbumInfo{}).Where("id=?", album.ID).UpdateColumn("updated_at", staleAt).Error)

	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var calls atomic.Int32
	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			started <- struct{}{}
			<-release
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<lfm status="ok"><album><tags><tag><name>Euro House</name></tag><tag><name>Synth-pop</name></tag></tags><wiki><content>fresh-notes</content></wiki></album></lfm>`)
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)

	cache := New(m.DB(), client, nil)
	startWorker(t, cache)

	// Returns stale row immediately while the refresh is still blocked on the network.
	info, err := cache.GetCachedAndRefresh(context.Background(), album.ID)
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Equal(t, []string{"old-genre"}, info.GetLastFMGenres())

	<-started

	// Second request while refresh is in flight also serves stale immediately and deduplicates.
	info2, err := cache.GetCachedAndRefresh(context.Background(), album.ID)
	require.NoError(t, err)
	require.NotNil(t, info2)
	require.Equal(t, []string{"old-genre"}, info2.GetLastFMGenres())

	close(release)

	// Once background refresh completes, subsequent reads see fresh genres without extra upstream calls.
	require.Eventually(t, func() bool {
		got, err := cache.GetCachedAndRefresh(context.Background(), album.ID)
		return err == nil && got != nil && got.LastFMGenres == "Euro House;Synth-pop"
	}, 2*time.Second, 10*time.Millisecond)

	require.Equal(t, int32(1), calls.Load())
}

func TestGetCachedAndRefreshColdMissReturnsNilAndPopulates(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	album := firstAlbum(t, m)

	release := make(chan struct{})
	var calls atomic.Int32
	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			<-release
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<lfm status="ok"><album><tags><tag><name>Ambient</name></tag></tags><wiki><content>cold-notes</content></wiki></album></lfm>`)
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)

	cache := New(m.DB(), client, nil)
	startWorker(t, cache)

	// Cold miss returns (nil, nil) immediately without waiting for upstream.
	info, err := cache.GetCachedAndRefresh(context.Background(), album.ID)
	require.NoError(t, err)
	require.Nil(t, info)

	close(release)

	require.Eventually(t, func() bool {
		got, err := cache.GetCachedAndRefresh(context.Background(), album.ID)
		return err == nil && got != nil && got.LastFMGenres == "Ambient" && got.LastFMNotes == "cold-notes"
	}, 2*time.Second, 10*time.Millisecond)

	require.Equal(t, int32(1), calls.Load())
}

func TestGetCachedAndRefreshTransientFailureBacksOffAndPreservesStale(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	album := firstAlbum(t, m)

	staleAt := time.Now().Add(-keepFor - time.Hour)
	require.NoError(t, m.DB().Save(&db.AlbumInfo{
		ID:           album.ID,
		LastFMGenres: "stale-genre",
	}).Error)
	require.NoError(t, m.DB().Model(&db.AlbumInfo{}).Where("id=?", album.ID).UpdateColumn("updated_at", staleAt).Error)

	var failUpstream atomic.Bool
	failUpstream.Store(true)
	var calls atomic.Int32
	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if failUpstream.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<lfm status="ok"><album><tags><tag><name>Recovered</name></tag></tags></album></lfm>`)
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)

	var clockMu sync.Mutex
	now := time.Now()
	cache := New(m.DB(), client, nil)
	cache.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	startWorker(t, cache)

	// Trigger refresh while upstream returns 500.
	info, err := cache.GetCachedAndRefresh(context.Background(), album.ID)
	require.NoError(t, err)
	require.Equal(t, "stale-genre", info.LastFMGenres)

	// Wait until failure backoff is installed and queue entry is cleared.
	require.Eventually(t, func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		_, inQueue := cache.queued[album.ID]
		_, backedOff := cache.failedUntil[album.ID]
		return !inQueue && backedOff
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(1), calls.Load())

	// Stale row must not have been bumped to fresh, and calls during backoff must not hit upstream.
	info2, err := cache.GetCachedAndRefresh(context.Background(), album.ID)
	require.NoError(t, err)
	require.Equal(t, "stale-genre", info2.LastFMGenres)
	require.True(t, now.Sub(info2.UpdatedAt) > keepFor)
	require.Equal(t, int32(1), calls.Load())

	// Advance clock past failure backoff and let upstream recover.
	failUpstream.Store(false)
	clockMu.Lock()
	now = now.Add(asyncFailureBackoff + time.Second)
	clockMu.Unlock()

	_, err = cache.GetCachedAndRefresh(context.Background(), album.ID)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		got, err := cache.GetCachedAndRefresh(context.Background(), album.ID)
		return err == nil && got != nil && got.LastFMGenres == "Recovered"
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(2), calls.Load())
}

func TestGetOrLookupCoalescesWithAsyncRefreshAndFallsBackToStale(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	album := firstAlbum(t, m)

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32
	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			started <- struct{}{}
			<-release
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<lfm status="ok"><album><tags><tag><name>Coalesced</name></tag></tags></album></lfm>`)
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)

	cache := New(m.DB(), client, nil)
	startWorker(t, cache)

	// Async refresh starts first via GetCachedAndRefresh.
	info, err := cache.GetCachedAndRefresh(context.Background(), album.ID)
	require.NoError(t, err)
	require.Nil(t, info)
	<-started

	// Concurrent GetOrLookup joins the in-flight singleflight lookup rather than sending a second request.
	lookupRes := make(chan *db.AlbumInfo, 1)
	lookupErr := make(chan error, 1)
	go func() {
		got, err := cache.GetOrLookup(context.Background(), album.ID)
		lookupRes <- got
		lookupErr <- err
	}()

	time.Sleep(25 * time.Millisecond)
	close(release)

	require.NoError(t, <-lookupErr)
	got := <-lookupRes
	require.NotNil(t, got)
	require.Equal(t, "Coalesced", got.LastFMGenres)
	require.Equal(t, int32(1), calls.Load())
}

func TestRunShutdownCancelsInFlightLookupWithoutWritingPartialRow(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	album := firstAlbum(t, m)

	started := make(chan struct{}, 1)
	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			started <- struct{}{}
			<-r.Context().Done()
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)

	cache := New(m.DB(), client, nil)
	cancel, done := startWorker(t, cache)

	info, err := cache.GetCachedAndRefresh(context.Background(), album.ID)
	require.NoError(t, err)
	require.Nil(t, info)
	<-started

	cancel()
	select {
	case runErr := <-done:
		require.ErrorIs(t, runErr, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit promptly on context cancellation")
	}

	// Must not have written an empty row on shutdown cancellation.
	got, err := cache.Get(context.Background(), album.ID)
	require.Error(t, err)
	require.Nil(t, got)
}

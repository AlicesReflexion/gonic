package albuminfocache

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/lastfm"
	"go.senan.xyz/gonic/lastfm/mockclient"
	"go.senan.xyz/gonic/mockfs"
	"go.senan.xyz/gonic/musicbrainz"
	"golang.org/x/time/rate"
)

func firstAlbum(t *testing.T, m *mockfs.MockFS) db.Album {
	t.Helper()
	var album db.Album
	require.NoError(t, m.DB().Where("tag_title != '' AND tag_album_artist != ''").First(&album).Error)
	require.Greater(t, album.ID, 0)
	return album
}

func newGate(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	ch := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(ch) }) }
	t.Cleanup(open)
	return ch, open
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
	release, openRelease := newGate(t)
	var calls atomic.Int32
	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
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

	openRelease()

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

	release, openRelease := newGate(t)
	var calls atomic.Int32
	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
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

	openRelease()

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

func TestLookupErrorClassificationMBPreservationAndEmptyTags(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()

	var albums []db.Album
	require.NoError(t, m.DB().Where("tag_title != '' AND tag_album_artist != ''").Order("id").Find(&albums).Error)
	require.GreaterOrEqual(t, len(albums), 4)

	// 1) Transient Last.fm XML error (code 29 rate limit) does not save/bump UpdatedAt.
	rateLimitClient := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<lfm status="failed"><error code="29">Rate limit exceeded</error></lfm>`)
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)
	cache1 := New(m.DB(), rateLimitClient, nil)
	_, err := cache1.Lookup(context.Background(), &albums[0])
	require.Error(t, err)
	_, getErr := cache1.Get(context.Background(), albums[0].ID)
	require.Error(t, getErr)

	// 2) Transient Last.fm HTTP 500 WITH a successful MusicBrainz release persists the release
	// group's disambiguation (not the release's) without advancing UpdatedAt to fresh, and
	// GetOrLookup still degrades to it.
	const mbid = "11111111-1111-1111-1111-111111111111"
	albums[1].TagBrainzID = mbid
	require.NoError(t, m.DB().Save(&albums[1]).Error)
	staleAt := time.Now().Add(-keepFor - time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, m.DB().Save(&db.AlbumInfo{
		ID:           albums[1].ID,
		LastFMGenres: "PreservedGenre",
	}).Error)
	require.NoError(t, m.DB().Model(&db.AlbumInfo{}).Where("id=?", albums[1].ID).UpdateColumn("updated_at", staleAt).Error)

	mbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"11111111-1111-1111-1111-111111111111","disambiguation":"24bit/96kHz","release-group":{"id":"rg","disambiguation":"Blue Album"}}`)
	}))
	t.Cleanup(mbSrv.Close)
	mbClient := musicbrainz.NewClient("agent")
	mbClient.BaseURL = mbSrv.URL + "/"
	mbClient.HTTPClient = mbSrv.Client()

	failClient := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)
	cache2 := New(m.DB(), failClient, mbClient)
	_, err = cache2.Lookup(context.Background(), &albums[1])
	require.Error(t, err)

	stored, err := cache2.Get(context.Background(), albums[1].ID)
	require.NoError(t, err)
	require.Equal(t, "PreservedGenre", stored.LastFMGenres)
	require.Equal(t, "Blue Album", stored.MusicBrainzDisambiguation)
	require.True(t, time.Since(stored.UpdatedAt) > keepFor)

	// GetOrLookup degrades gracefully to the stored row on transient upstream failure.
	fallback, err := cache2.GetOrLookup(context.Background(), albums[1].ID)
	require.NoError(t, err)
	require.Equal(t, "PreservedGenre", fallback.LastFMGenres)
	require.Equal(t, "Blue Album", fallback.MusicBrainzDisambiguation)

	// 3) Permanent Last.fm XML error (code 6 "Album not found") negative-caches for 30 days.
	notFoundClient := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<lfm status="failed"><error code="6">Album not found</error></lfm>`)
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)
	cache3 := New(m.DB(), notFoundClient, nil)
	neg, err := cache3.Lookup(context.Background(), &albums[2])
	require.NoError(t, err)
	require.Equal(t, albums[2].ID, neg.ID)
	require.True(t, time.Since(neg.UpdatedAt) < time.Minute)

	// 4) Bad/suspended API key (codes 10, 26) does NOT negative-cache for 30 days.
	for _, code := range []uint{10, 26} {
		badKeyClient := lastfm.NewClientCustom(
			"agent",
			mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				fmt.Fprintf(w, `<lfm status="failed"><error code="%d">bad key</error></lfm>`, code)
			}),
			func() (string, string, string, error) { return "bad", "secret", "", nil },
		)
		badCache := New(m.DB(), badKeyClient, nil)
		_, err := badCache.Lookup(context.Background(), &albums[3])
		require.Error(t, err)
		_, getErr := badCache.Get(context.Background(), albums[3].ID)
		require.Error(t, getErr)
	}

	// 5) Transient HTTP 500 with NO MusicBrainz release writes nothing on cold album
	// and preserves existing stale UpdatedAt without bumping it.
	_, err = cache2.Lookup(context.Background(), &albums[3])
	require.Error(t, err)
	_, getErr = cache2.Get(context.Background(), albums[3].ID)
	require.Error(t, getErr)

	staleOnlyAt := time.Now().Add(-keepFor - 2*time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, m.DB().Save(&db.AlbumInfo{
		ID:           albums[3].ID,
		LastFMGenres: "StillStale",
	}).Error)
	require.NoError(t, m.DB().Model(&db.AlbumInfo{}).Where("id=?", albums[3].ID).UpdateColumn("updated_at", staleOnlyAt).Error)
	failNoMB := New(m.DB(), failClient, nil)
	_, err = failNoMB.Lookup(context.Background(), &albums[3])
	require.Error(t, err)
	stillStale, err := failNoMB.Get(context.Background(), albums[3].ID)
	require.NoError(t, err)
	require.Equal(t, "StillStale", stillStale.LastFMGenres)
	require.Equal(t, staleOnlyAt, stillStale.UpdatedAt.UTC().Truncate(time.Second))

	// 6) Semicolon inside a tag name is sanitized so it does not split into two genres,
	// and a successful empty tag list clears previously cached LastFMGenres.
	semiClient := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<lfm status="ok"><album><tags><tag><name>rock;pop</name></tag></tags></album></lfm>`)
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)
	semiRes, err := New(m.DB(), semiClient, nil).Lookup(context.Background(), &albums[1])
	require.NoError(t, err)
	require.Equal(t, []string{"rock pop"}, semiRes.GetLastFMGenres())

	emptyTagsClient := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<lfm status="ok"><album><tags></tags></album></lfm>`)
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)
	cache5 := New(m.DB(), emptyTagsClient, nil)
	cleared, err := cache5.Lookup(context.Background(), &albums[1])
	require.NoError(t, err)
	require.Empty(t, cleared.LastFMGenres)
	require.True(t, time.Since(cleared.UpdatedAt) < time.Minute)
}

func TestUnconfiguredToConfiguredAndGetOrLookupBackoff(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()

	var albums []db.Album
	require.NoError(t, m.DB().Where("tag_title != '' AND tag_album_artist != ''").Order("id").Find(&albums).Error)
	require.GreaterOrEqual(t, len(albums), 2)

	// 1) Unconfigured -> configured transition: while unconfigured, GetOrLookup caches MB-only
	// rows for 30 days (no repeated MB queries or errors); once credentials become configured,
	// syncConfigState expires unenriched rows so they immediately fetch Last.fm genres.
	const mbid = "33333333-3333-3333-3333-333333333333"
	albums[0].TagBrainzID = mbid
	require.NoError(t, m.DB().Save(&albums[0]).Error)

	var mbCalls atomic.Int32
	mbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mbCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"33333333-3333-3333-3333-333333333333","release-group":{"id":"rg","disambiguation":"remaster"}}`)
	}))
	t.Cleanup(mbSrv.Close)
	mbClient := musicbrainz.NewClient("agent")
	mbClient.BaseURL = mbSrv.URL + "/"
	mbClient.HTTPClient = mbSrv.Client()

	var configured atomic.Bool
	var calls atomic.Int32
	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<lfm status="ok"><album><tags><tag><name>Enriched</name></tag></tags></album></lfm>`)
		}),
		func() (string, string, string, error) {
			if !configured.Load() {
				return "", "", "", lastfm.ErrNotConfigured
			}
			return "key", "secret", "", nil
		},
	)

	cache := New(m.DB(), client, mbClient)
	unconf1, err := cache.GetOrLookup(context.Background(), albums[0].ID)
	require.NoError(t, err)
	require.Equal(t, "remaster", unconf1.MusicBrainzDisambiguation)
	require.Equal(t, int32(0), calls.Load())
	require.Equal(t, int32(1), mbCalls.Load())

	// Repeated call while still unconfigured serves the 30-day cached MB row without re-querying MB.
	unconf2, err := cache.GetOrLookup(context.Background(), albums[0].ID)
	require.NoError(t, err)
	require.Equal(t, "remaster", unconf2.MusicBrainzDisambiguation)
	require.Equal(t, int32(1), mbCalls.Load())

	// Once Last.fm credentials become configured - even across a process restart (new AlbumInfoCache) -
	// persisted unconfigured rows expire and enrich immediately.
	configured.Store(true)
	restartedCache := New(m.DB(), client, mbClient)
	enriched, err := restartedCache.GetOrLookup(context.Background(), albums[0].ID)
	require.NoError(t, err)
	require.Equal(t, "Enriched", enriched.LastFMGenres)
	require.Equal(t, int32(1), calls.Load())

	// In-flight race: if credentials become configured while an unconfigured Lookup is running,
	// it must NOT write a fresh 30-day MB-only row.
	var album2 db.Album
	require.NoError(t, m.DB().Where("tag_title != '' AND tag_album_artist != '' AND id NOT IN (?,?)", albums[0].ID, albums[1].ID).First(&album2).Error)
	album2.TagBrainzID = mbid
	require.NoError(t, m.DB().Save(&album2).Error)
	var raceConfigured atomic.Bool
	mbRaceSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate credentials being configured while MusicBrainz lookup is in flight.
		raceConfigured.Store(true)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"33333333-3333-3333-3333-333333333333","release-group":{"id":"rg","disambiguation":"raced"}}`)
	}))
	t.Cleanup(mbRaceSrv.Close)
	mbRaceClient := musicbrainz.NewClient("agent")
	mbRaceClient.BaseURL = mbRaceSrv.URL + "/"
	mbRaceClient.HTTPClient = mbRaceSrv.Client()
	raceClient := lastfm.NewClient("agent", func() (string, string, string, error) {
		if !raceConfigured.Load() {
			return "", "", "", lastfm.ErrNotConfigured
		}
		return "key", "secret", "", nil
	})
	raceCache := New(m.DB(), raceClient, mbRaceClient)
	_, err = raceCache.Lookup(context.Background(), &album2)
	require.Error(t, err)
	racedRow, err := raceCache.Get(context.Background(), album2.ID)
	require.NoError(t, err)
	require.Equal(t, "raced", racedRow.MusicBrainzDisambiguation)
	require.True(t, racedRow.UpdatedAt.IsZero())

	// 2) Repeated GetOrLookup during a transient outage respects the 5-minute backoff
	// and serves stale data without hammering upstream.
	staleAt := time.Now().Add(-keepFor - time.Hour)
	require.NoError(t, m.DB().Save(&db.AlbumInfo{
		ID:           albums[1].ID,
		LastFMGenres: "StaleGenre",
	}).Error)
	require.NoError(t, m.DB().Model(&db.AlbumInfo{}).Where("id=?", albums[1].ID).UpdateColumn("updated_at", staleAt).Error)

	var failCalls atomic.Int32
	failClient := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			failCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)
	cache2 := New(m.DB(), failClient, nil)
	got1, err := cache2.GetOrLookup(context.Background(), albums[1].ID)
	require.NoError(t, err)
	require.Equal(t, "StaleGenre", got1.LastFMGenres)
	require.Equal(t, int32(1), failCalls.Load())

	// Second and third calls during backoff serve stale data with zero extra upstream requests.
	got2, err := cache2.GetOrLookup(context.Background(), albums[1].ID)
	require.NoError(t, err)
	require.Equal(t, "StaleGenre", got2.LastFMGenres)
	got3, err := cache2.GetOrLookup(context.Background(), albums[1].ID)
	require.NoError(t, err)
	require.Equal(t, "StaleGenre", got3.LastFMGenres)
	require.Equal(t, int32(1), failCalls.Load())

	// 3) refreshOne skips an already-queued album if a foreground failure installed backoff first,
	// and preserves the backoff entry instead of clearing it.
	cache2.refreshOne(context.Background(), albums[1].ID)
	require.Equal(t, int32(1), failCalls.Load())
	require.True(t, cache2.inFailureBackoff(albums[1].ID))
}

func TestGetOrLookupCoalescesWithAsyncRefresh(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	album := firstAlbum(t, m)

	started := make(chan struct{}, 2)
	joined := make(chan struct{}, 2)
	release, openRelease := newGate(t)
	var calls atomic.Int32
	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<lfm status="ok"><album><tags><tag><name>Coalesced</name></tag></tags></album></lfm>`)
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)

	cache := New(m.DB(), client, nil)
	cache.onSingleflightJoined = func() { joined <- struct{}{} }
	startWorker(t, cache)

	// Async refresh starts first via GetCachedAndRefresh.
	info, err := cache.GetCachedAndRefresh(context.Background(), album.ID)
	require.NoError(t, err)
	require.Nil(t, info)
	<-started
	<-joined // worker joined singleflight

	// Concurrent GetOrLookup deterministically joins the active singleflight BEFORE release opens.
	lookupDone := make(chan struct{})
	var got *db.AlbumInfo
	var lookupErr error
	go func() {
		defer close(lookupDone)
		got, lookupErr = cache.GetOrLookup(context.Background(), album.ID)
	}()

	<-joined // foreground GetOrLookup is now registered on the in-flight singleflight

	select {
	case <-lookupDone:
		t.Fatal("GetOrLookup returned before shared in-flight lookup completed")
	default:
	}

	openRelease()
	<-lookupDone

	require.NoError(t, lookupErr)
	require.NotNil(t, got)
	require.Equal(t, "Coalesced", got.LastFMGenres)
	require.Equal(t, int32(1), calls.Load())
}

func TestRefreshOneUntaggedMissingAndDuplicateRun(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()

	// Seed an album missing artist/title metadata.
	untagged := db.Album{LeftPath: "u", RightPath: "untagged", RootDir: "/"}
	require.NoError(t, m.DB().Save(&untagged).Error)

	cache := New(m.DB(), nil, nil)
	startWorker(t, cache)

	// Second concurrent Run must fail with "already running".
	require.ErrorContains(t, cache.Run(context.Background()), "already running")

	// Untagged album and nonexistent album both record failure backoff and write nothing.
	const missingID = 999999
	require.True(t, cache.enqueueRefresh(untagged.ID))
	require.True(t, cache.enqueueRefresh(missingID))

	require.Eventually(t, func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		_, uBackoff := cache.failedUntil[untagged.ID]
		_, mBackoff := cache.failedUntil[missingID]
		return uBackoff && mBackoff && len(cache.queued) == 0
	}, 2*time.Second, 10*time.Millisecond)

	_, err := cache.Get(context.Background(), untagged.ID)
	require.Error(t, err)
	_, err = cache.Get(context.Background(), missingID)
	require.Error(t, err)
}

func TestQueueFullAndBackoffEviction(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	cache := New(m.DB(), nil, nil)

	// Enqueue up to asyncQueueSize without starting worker; overflow drops without blocking.
	for i := 1; i <= asyncQueueSize; i++ {
		require.True(t, cache.enqueueRefresh(i))
	}
	require.False(t, cache.enqueueRefresh(asyncQueueSize+1))

	// Backoff map stays bounded at maxBackoffEntries, pruning expired entries first then oldest.
	base := time.Now()
	cache.mu.Lock()
	for i := 0; i < maxBackoffEntries; i++ {
		cache.failedUntil[i] = base.Add(time.Duration(i+1) * time.Second)
	}
	cache.recordFailureLocked(999999, base)
	require.Equal(t, maxBackoffEntries, len(cache.failedUntil))
	_, oldestStillPresent := cache.failedUntil[0]
	require.False(t, oldestStillPresent)
	_, addedPresent := cache.failedUntil[999999]
	require.True(t, addedPresent)
	cache.mu.Unlock()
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

func TestManualNotes(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	album := firstAlbum(t, m)
	album.TagBrainzID = "11111111-1111-1111-1111-111111111111"
	require.NoError(t, m.DB().Save(&album).Error)

	mbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"11111111-1111-1111-1111-111111111111","release-group":{"id":"rg","disambiguation":"Blue Album"}}`)
	}))
	t.Cleanup(mbSrv.Close)
	mbClient := musicbrainz.NewClient("agent")
	mbClient.BaseURL = mbSrv.URL + "/"
	mbClient.HTTPClient = mbSrv.Client()
	mbClient.Limiter = rate.NewLimiter(rate.Inf, 1)

	const manual = "Line one <3.\n\nLine two  ."
	const (
		found       = `<lfm status="ok"><album><url>https://last.fm/album</url><wiki><content>Last.fm notes</content></wiki></album></lfm>`
		rateLimited = `<lfm status="failed"><error code="29">Rate limit exceeded</error></lfm>`
	)
	var response string
	var onLookup func()
	configured := true
	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, _ *http.Request) {
			onLookup()
			fmt.Fprint(w, response)
		}),
		func() (string, string, string, error) {
			if !configured {
				return "", "", "", lastfm.ErrNotConfigured
			}
			return "key", "secret", "", nil
		},
	)
	cache := New(m.DB(), client, mbClient)
	set := func(text string) {
		require.NoError(t, SetManualNotes(m.DB(), album.ID, text))
	}
	stored := func() *db.AlbumInfo {
		info, err := cache.Get(context.Background(), album.ID)
		require.NoError(t, err)
		return info
	}

	// written before the first lookup. the lookup still runs, and fills in only the rest
	set(manual)
	response, onLookup = found, func() {}
	info, err := cache.GetOrLookup(context.Background(), album.ID)
	require.NoError(t, err)
	require.Equal(t, manual, Notes(info))
	require.Equal(t, "https://last.fm/album", info.LastFMURL)
	require.Equal(t, "Blue Album", info.MusicBrainzDisambiguation)

	// handed back to Last.fm, which is asked again without waiting for the info to expire
	set("")
	info, err = cache.GetOrLookup(context.Background(), album.ID)
	require.NoError(t, err)
	require.False(t, info.Manual)
	require.Equal(t, "Last.fm notes\n\nBlue Album.", Notes(info))

	// written while a lookup is running, whether that one succeeds or not
	for _, res := range []string{found, rateLimited} {
		set("")
		response, onLookup = res, func() { set(manual) }
		_, err := cache.Lookup(context.Background(), &album)
		require.Equal(t, res == rateLimited, err != nil)
		require.True(t, stored().Manual)
		require.Equal(t, manual, Notes(stored()))
	}

	// a lookup without an api key only has facts from MusicBrainz
	configured = false
	_, err = cache.Lookup(context.Background(), &album)
	require.NoError(t, err)
	require.Equal(t, manual, Notes(stored()))
}

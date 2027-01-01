package relations

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/deps"
	"go.senan.xyz/gonic/lastfm"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

type answer struct {
	relations  []lastfm.Relation
	works      []lastfm.Work
	status     string // ok if empty
	retryAfter int
	err        error
}

type fixture struct {
	*Finder
	t        *testing.T
	answers  map[string]answer // by "source title"
	asked    []string
	scanning bool
	during   func() // a request
}

func (f *fixture) TrackGetRelations(_ context.Context, source, artistName, trackName, mbid, albumMBID string) (lastfm.Relations, error) {
	f.asked = append(f.asked, fmt.Sprintf("%s|%s|%s|%s", artistName, trackName, mbid, albumMBID))
	if f.during != nil {
		f.during()
	}
	a := f.answers[source+" "+trackName]
	if a.status == "" {
		a.status = "ok"
	}
	return lastfm.Relations{
		Relations: a.relations, Works: a.works,
		Sources: []lastfm.RelationSource{{Name: source, Status: a.status, RetryAfter: a.retryAfter}},
	}, a.err
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dbc, err := db.NewMock(deps.DBDriverOptions())
	require.NoError(t, err)
	t.Cleanup(func() { dbc.Close() })
	f := &fixture{t: t, answers: map[string]answer{}}
	f.Finder = New(dbc, f, func() bool { return f.scanning })
	return f
}

func (f *fixture) addAlbum(name string) *db.Album {
	f.t.Helper()
	album := &db.Album{RightPath: name, TagTitle: name, TagBrainzID: "album-" + name}
	require.NoError(f.t, f.dbc.Create(album).Error)
	return album
}

func (f *fixture) addSong(album *db.Album, artist, title, mbid string) *db.Track {
	f.t.Helper()
	track := &db.Track{AlbumID: album.ID, Filename: artist + title + mbid, TagTrackArtist: artist, TagTitle: title, TagBrainzID: mbid}
	require.NoError(f.t, f.dbc.Create(track).Error)
	return track
}

// ask has a source ask until there is a reason to wait, and returns what was asked
func (f *fixture) ask(name string) ([]string, time.Duration) {
	f.t.Helper()
	f.asked = nil
	s := f.sources[slices.IndexFunc(f.sources, func(s *source) bool { return s.name == name })]
	for {
		pause, err := s.askSome(f.t.Context())
		require.NoError(f.t, err)
		if pause > 0 {
			return f.asked, pause
		}
	}
}

func (f *fixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	require.NoError(f.t, f.db.QueryRow("SELECT count(*) FROM "+query, args...).Scan(&n))
	return n
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	require.NoError(f.t, f.dbc.Exec(query, args...).Error)
}

func TestAskAll(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	one, two := f.addAlbum("one"), f.addAlbum("two")
	f.addSong(one, "a", "1", "m1")
	f.addSong(two, "a", "2", "m2")
	f.addSong(one, "a", "3", "")

	// not before someone wants it
	asked, pause := f.ask(MusicBrainz)
	require.Empty(t, asked)
	require.Equal(t, idlePause, pause)
	require.NoError(t, f.Start())

	f.scanning = true
	asked, pause = f.ask(MusicBrainz)
	require.Empty(t, asked)
	require.Equal(t, scanPause, pause)
	f.scanning = false

	// by album, the newest first
	f.answers["musicbrainz 3"] = answer{status: "unknown"}
	all := []string{"a|2|m2|album-two", "a|1|m1|album-one", "a|3||album-one"}
	asked, pause = f.ask(MusicBrainz)
	require.Equal(t, all, asked)
	require.Equal(t, idlePause, pause)

	// each source by itself, and everything once
	asked, _ = f.ask(MusicBrainz)
	require.Empty(t, asked)
	asked, _ = f.ask(Genius)
	require.Equal(t, all, asked)
	f.Finder = New(f.dbc, f, f.isScanning)
	asked, _ = f.ask(Genius)
	require.Empty(t, asked)

	f.addSong(two, "a", "4", "m4")
	asked, _ = f.ask(Genius)
	require.Equal(t, []string{"a|4|m4|album-two"}, asked)
}

func TestStoreAnswer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	require.NoError(t, f.Start())
	track := f.addSong(f.addAlbum("one"), "a", "1", "m1")
	sample := lastfm.Relation{Type: "samples", Name: "x", Artist: "y", MBID: "z", Work: "w"}
	f.answers["genius 1"] = answer{relations: []lastfm.Relation{sample, sample}}
	f.answers["musicbrainz 1"] = answer{relations: []lastfm.Relation{sample}, works: []lastfm.Work{{MBID: "w1", Name: "1", Cover: true}, {MBID: "w2", Name: "2"}}}
	f.ask(Genius)
	f.ask(MusicBrainz)
	require.Equal(t, 3, f.count(`song_relations WHERE track_id=? AND (type, name, artist, mbid, work)=('samples', 'x', 'y', 'z', 'w')`, track.ID))
	require.Equal(t, 1, f.count(`song_works WHERE track_id=? AND (mbid, name, cover)=('w1', '1', 1)`, track.ID))
	require.Equal(t, 1, f.count(`song_works WHERE track_id=? AND (mbid, name, cover)=('w2', '2', 0)`, track.ID))

	// a scan that changes nothing
	require.NoError(t, f.dbc.Save(track).Error)
	asked, _ := f.ask(Genius)
	require.Empty(t, asked)

	// new tags are a reason to ask again. until then, the old answer stays
	track.TagTitle = "2"
	require.NoError(t, f.dbc.Save(track).Error)
	require.Equal(t, 3, f.count(`song_relations`))
	asked, _ = f.ask(Genius)
	require.Equal(t, []string{"a|2|m1|album-one"}, asked)
	require.Equal(t, 1, f.count(`song_relations`))
	require.Equal(t, 2, f.count(`song_works`))
	f.ask(MusicBrainz)
	require.Equal(t, 0, f.count(`song_relations`))
	require.Equal(t, 0, f.count(`song_works`))

	require.NoError(t, f.dbc.Delete(track).Error)
	require.Equal(t, 0, f.count(`song_lookups`))
}

func TestFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	require.NoError(t, f.Start())
	album := f.addAlbum("one")
	for i := range 6 {
		f.addSong(album, "a", fmt.Sprint(i), "")
	}
	retry := func(title string) time.Duration {
		var ms int64
		require.NoError(t, f.db.QueryRow(`SELECT coalesce(retry, 0) FROM song_lookups JOIN tracks ON tracks.id=track_id WHERE tag_title=?`, title).Scan(&ms))
		return time.Until(time.UnixMilli(ms))
	}

	// some that fail don't keep it from asking about the others
	f.answers["genius 0"] = answer{err: errors.New("timeout")}
	f.answers["genius 1"] = answer{status: "failed", retryAfter: 60}
	f.answers["genius 3"] = answer{status: "failed", retryAfter: 7200}
	asked, pause := f.ask(Genius)
	require.Len(t, asked, 6)
	require.Equal(t, idlePause, pause)
	require.InDelta(t, minRetry, retry("0"), float64(time.Minute))
	require.InDelta(t, minRetry, retry("1"), float64(time.Minute))
	require.InDelta(t, 2*time.Hour, retry("3"), float64(time.Minute))

	// they get asked again after a while, which gets longer
	asked, _ = f.ask(Genius)
	require.Empty(t, asked)
	f.exec(`UPDATE song_lookups SET retry=1 WHERE retry IS NOT NULL`)
	f.answers = map[string]answer{"genius 0": f.answers["genius 0"]}
	asked, _ = f.ask(Genius)
	require.Len(t, asked, 3)
	require.InDelta(t, 2*minRetry, retry("0"), float64(time.Minute))
	require.Negative(t, retry("1"))
	require.Equal(t, 1, f.count(`song_lookups WHERE retry IS NOT NULL`))

	// if all fail, it's the source
	for i := range 6 {
		f.answers["musicbrainz "+fmt.Sprint(i)] = answer{status: "failed", retryAfter: 5000}
	}
	asked, pause = f.ask(MusicBrainz)
	require.Len(t, asked, maxFailures)
	require.Equal(t, 5000*time.Second, pause)
	// and one is enough to see that it still does
	asked, _ = f.ask(MusicBrainz)
	require.Len(t, asked, 1)
	f.answers = map[string]answer{}
	asked, pause = f.ask(MusicBrainz)
	require.Len(t, asked, 2)
	require.Equal(t, idlePause, pause)
}

func TestTagsChangeMeanwhile(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	require.NoError(t, f.Start())
	track := f.addSong(f.addAlbum("one"), "a", "typo", "")
	gone := f.addSong(f.addAlbum("two"), "a", "gone", "")
	f.answers["genius typo"] = answer{status: "unknown"}
	f.during = func() {
		f.during = nil
		track.TagTitle = "right"
		require.NoError(t, f.dbc.Save(track).Error)
		require.NoError(t, f.dbc.Delete(gone).Error)
	}
	asked, _ := f.ask(Genius)
	require.Equal(t, []string{"a|gone||album-two", "a|typo||album-one", "a|right||album-one"}, asked)
	require.Equal(t, 1, f.count(`song_lookups WHERE status='ok'`))
	require.Equal(t, 1, f.count(`song_lookups`))
}

func TestAlbumFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	require.NoError(t, f.Start())
	one, two := f.addAlbum("one"), f.addAlbum("two")
	for i := range 4 {
		f.addSong(one, "a", fmt.Sprintf("one %d", i), "")
		f.addSong(two, "a", fmt.Sprintf("two %d", i), "")
		f.answers[fmt.Sprintf("musicbrainz two %d", i)] = answer{status: "failed", retryAfter: 60}
	}
	// the other album doesn't have to wait
	asked, pause := f.ask(MusicBrainz)
	require.Equal(t, "a|two 0||album-two", asked[0])
	require.Equal(t, []string{"a|one 0||album-one", "a|one 1||album-one", "a|one 2||album-one", "a|one 3||album-one"}, asked[1:5])
	// then there is nothing left but this one
	require.Len(t, asked, 8)
	require.Equal(t, minPause, pause)
}

// package classical waits for the works of these songs, so they don't have to wait for all others
func TestClassicalFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	classical := f.addAlbum("classical")
	sonata := f.addSong(classical, "pianist", "Sonata", "")
	require.NoError(t, f.dbc.Exec(`INSERT INTO genres (id, name) VALUES (1, 'Classical')`).Error)
	require.NoError(t, f.dbc.Exec(`INSERT INTO album_genres (album_id, genre_id) VALUES (?, 1)`, classical.ID).Error)
	other := f.addSong(f.addAlbum("other"), "band", "Song", "")

	next := func(s *source) []int {
		songs, err := s.nextSongs(t.Context(), time.Now())
		require.NoError(t, err)
		var ids []int
		for _, song := range songs {
			ids = append(ids, song.id)
		}
		return ids
	}
	require.Equal(t, []int{sonata.ID}, next(f.sources[0]))
	require.Equal(t, []int{other.ID, sonata.ID}, next(f.sources[1]))
	require.NoError(t, f.dbc.Exec(`INSERT INTO song_lookups (source, track_id, status) VALUES (?, ?, 'ok')`, MusicBrainz, sonata.ID).Error)
	require.Equal(t, []int{other.ID}, next(f.sources[0]))
}

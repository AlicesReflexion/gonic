package library

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.senan.xyz/wrtag/tags/normtag"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/mockfs"
)

// client keeps a copy of the library like a real one would
type client struct {
	f        *fixture
	userID   int
	revision string
	tables   map[string]map[string]map[string]any // table, ID, column
}

type content struct {
	Type, Revision string
	Version        int
	More           bool
	MusicFolders   []string
	Tables         map[string]map[string][]any
	Removed        map[string][]string
}

func (f *fixture) newClient(userID int) *client {
	f.t.Helper()
	c := &client{f: f, userID: userID}
	c.load(false)
	return c
}

func (c *client) load(fresh bool) {
	t := c.f.t
	t.Helper()
	var data []byte
	if fresh {
		file, err := c.f.buildFile(t.Context(), c.userID)
		require.NoError(t, err)
		data = file.data
	} else {
		var err error
		data, err = c.f.File(t.Context(), c.userID)
		require.NoError(t, err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	var file content
	require.NoError(t, json.NewDecoder(gz).Decode(&file))
	require.Equal(t, Version, file.Version)
	require.Equal(t, []string{"music"}, file.MusicFolders)
	c.tables = map[string]map[string]map[string]any{}
	for name := range file.Tables {
		c.tables[name] = map[string]map[string]any{}
	}
	require.Len(t, c.tables, 11)
	c.apply(file)
}

func (c *client) apply(content content) {
	c.revision = content.Revision
	for name, columns := range content.Tables {
		for i, id := range columns["id"] {
			row := map[string]any{}
			for column, values := range columns {
				require.Len(c.f.t, values, len(columns["id"]))
				row[column] = values[i]
			}
			c.tables[name][id.(string)] = row
		}
	}
	for name, ids := range content.Removed {
		for _, id := range ids {
			delete(c.tables[name], id)
		}
	}
}

func (c *client) catchUp() (pages int) {
	t := c.f.t
	t.Helper()
	for more := true; more; pages++ {
		changes, err := c.f.Changes(t.Context(), c.userID, c.revision)
		require.NoError(t, err)
		var page content
		require.NoError(t, json.Unmarshal(changes.Data, &page), string(changes.Data))
		require.Equal(t, "changes", page.Type)
		require.Equal(t, changes.Revision, page.Revision)
		require.Equal(t, changes.More, page.More)
		require.Equal(t, changes.Empty, len(page.Tables)+len(page.Removed) == 0)
		c.apply(page)
		more = page.More
	}
	return pages
}

func (c *client) requireUpToDate() {
	c.f.t.Helper()
	require.NoError(c.f.t, c.f.Sync(c.f.t.Context()))
	c.catchUp()
	fresh := &client{f: c.f, userID: c.userID}
	fresh.load(true)
	require.Equal(c.f.t, fresh.revision, c.revision)
	require.Equal(c.f.t, fresh.tables, c.tables)
}

func (c *client) requireReset() {
	c.f.t.Helper()
	_, err := c.f.Changes(c.f.t.Context(), c.userID, c.revision)
	require.ErrorIs(c.f.t, err, ErrReset)
}

func TestFile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.SetTrack("artist-0/album-1/track-2.flac", func(info *mockfs.TagInfo) {
		normtag.Set(info.Tags, normtag.Title, "a \"title\"\nwith \xff")
		normtag.Set(info.Tags, normtag.Artists, "artist-0", "someone else")
		normtag.Set(info.Tags, normtag.ArtistsCredit, "artist-0", "Someone")
		normtag.Set(info.Tags, normtag.Composer, "composer")
		normtag.Set(info.Tags, normtag.Genre, "genre")
		normtag.Set(info.Tags, normtag.ReplayGainTrackGain, "-3.3 dB")
		normtag.Set(info.Tags, normtag.ReplayGainTrackPeak, "0.95")
		normtag.Set(info.Tags, normtag.TrackNumber, "3")
		normtag.Set(info.Tags, normtag.DiscNumber, "2")
	})
	f.ScanAndClean()
	album, track := f.track(0, 1, 2)
	created := time.Date(2020, 1, 2, 3, 4, 5, 678e6, time.UTC)
	f.exec(`UPDATE tracks SET created_at=?, length=100, bitrate=900, size=5 WHERE id=?`, created, track)
	f.exec(`UPDATE albums SET created_at=?, cover='cover.jpg', tag_release_type='album' WHERE id=?`, created, album)
	f.exec(`INSERT INTO album_infos (id, last_fm_genres) VALUES (?, 'A; b;a')`, album)
	f.exec(`INSERT INTO track_plays (user_id, track_id, time, count, length) VALUES (1, ?, ?, 2, 200)`, track, created)
	f.exec(`INSERT INTO track_stars (user_id, track_id, star_date) VALUES (1, ?, ?)`, track, created)

	artistID := func(name string) string {
		return fmt.Sprintf("ar-%d", f.id(`SELECT id FROM artists WHERE name=?`, name))
	}
	albumID, trackID := fmt.Sprintf("al-%d", album), fmt.Sprintf("tr-%d", track)
	artist, other := artistID("artist-0"), artistID("someone else")
	ms := float64(created.UnixMilli())

	c := f.newClient(1)
	require.Equal(t, map[string]any{
		"id": trackID, "albumId": albumID, "title": "a \"title\"\nwith \uFFFD", "titleLatin": "a \"title\"\nwith ",
		"artists": []any{artist, []any{other, "Someone"}}, "contributors": []any{[]any{"composer", artistID("composer")}},
		"track": 3.0, "discNumber": 2.0, "year": 2021.0, "genres": []any{"genre"},
		"duration": 100.0, "bitRate": 900.0, "size": 5.0, "contentType": db.AudioMIME("track-2.flac"), "filename": "track-2.flac",
		"created": ms, "ownCoverArt": false,
		"trackGain": -3.3, "trackPeak": 0.95, "albumGain": 0.0, "albumPeak": 0.0,
	}, c.tables["songs"][trackID])
	require.Equal(t, map[string]any{
		"id": albumID, "name": "album-1", "nameLatin": nil, "artists": []any{artist}, "created": ms, "year": 2021.0,
		"genres": []any{}, "lastFmGenres": []any{"A", "b"}, "songCount": 3.0,
		"duration": float64(f.id(`SELECT sum(length) FROM tracks WHERE album_id=?`, album)),
		"coverArt": albumID, "animatedCoverArt": nil, "releaseTypes": []any{"Album"}, "recordLabels": []any{},
		"discTitles": []any{}, "version": "Deluxe Edition", "path": "artist-0" + string(filepath.Separator) + "album-1", "musicFolder": 0.0,
	}, c.tables["albums"][albumID])
	require.Equal(t, map[string]any{
		"id": artist, "name": "artist-0", "nameLatin": nil, "sortName": nil, "sortNameLatin": nil,
		"albumCount": 3.0, "roles": []any{"albumartist", "artist"}, "coverArt": albumID,
	}, c.tables["artists"][artist])
	require.Equal(t, map[string]any{
		"id": trackID, "starred": ms, "rating": 0.0, "playCount": 2.0, "playDuration": 200.0, "played": ms,
	}, c.tables["userSongs"][trackID])
	require.Len(t, c.tables["genres"], 1)

	// what an admin picked comes first, and hides what people on Last.fm say
	f.exec(`INSERT INTO genres (name) VALUES ('picked')`)
	f.exec(`INSERT INTO album_genres (album_id, genre_id, manual) SELECT ?, id, name='picked' FROM genres`, album)
	c.requireUpToDate()
	require.Equal(t, []any{"picked", "genre"}, c.tables["albums"][albumID]["genres"])
	require.Nil(t, c.tables["albums"][albumID]["lastFmGenres"])
}

func TestChanges(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.exec(`INSERT INTO users (id, name, password) VALUES (2, 'other', 'other')`)
	c := f.newClient(1)
	other := f.newClient(2)
	album, track := f.track(0, 1, 2)

	for _, change := range []func(){
		func() {},
		func() { f.exec(`INSERT INTO track_ratings (user_id, track_id, rating) VALUES (1, ?, 3)`, track) },
		func() {
			f.exec(`INSERT INTO album_stars (user_id, album_id, star_date) VALUES (2, ?, ?)`, album, time.Now())
		},
		func() { f.exec(`UPDATE track_ratings SET rating=4`) },
		func() {
			f.SetTrack("artist-0/album-1/track-2.flac", func(info *mockfs.TagInfo) {
				normtag.Set(info.Tags, normtag.Title, "other title")
				normtag.Set(info.Tags, normtag.Genre, "genre")
			})
			f.ScanAndClean()
		},
		func() { f.exec(`UPDATE genres SET name='other genre'`) },
		func() { f.RemoveAll("artist-0"); f.ScanAndClean() },
	} {
		change()
		c.requireUpToDate()
		other.requireUpToDate()
	}
	require.Empty(t, c.tables["userAlbums"])
	require.Empty(t, c.tables["userSongs"])
	require.Len(t, c.tables["albums"], 6)
}

func TestChangesPages(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	c := f.newClient(1)
	album, _ := f.track(0, 0, 0)
	for i := range 2 * pageRows {
		f.exec(`INSERT INTO tracks (album_id, filename) VALUES (?, ?)`, album, fmt.Sprint(i))
	}
	require.NoError(t, f.Sync(t.Context()))
	require.Equal(t, 3, c.catchUp())
	c.requireUpToDate()
}

// what was written but not synced yet must not get to clients. if it is undone before the sync, they
// would never hear of that
func TestChangesRestoredBetweenPages(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	c := f.newClient(1)
	album, track := f.track(0, 0, 0)
	change := func(query string, args ...any) {
		f.exec(query, args...)
		require.NoError(t, f.Sync(t.Context()))
	}
	change(`UPDATE tracks SET tag_title='first' WHERE id=?`, track)
	change(`INSERT INTO tracks (album_id, filename) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) SELECT ?, i FROM n`, pageRows, album)
	backup := filepath.Join(t.TempDir(), "backup.db")
	f.exec(`VACUUM INTO ?`, backup)
	change(`UPDATE tracks SET tag_title='second' WHERE id=?`, track)

	// the track isn't in the first page, as it changed again after everything there
	page, err := f.Changes(t.Context(), 1, c.revision)
	require.NoError(t, err)
	require.True(t, page.More)
	f.restart()
	_, err = f.Changes(t.Context(), 1, page.Revision)
	require.NoError(t, err)

	// so the client doesn't know what the backup has
	dbc, err := db.New(backup, nil, false)
	require.NoError(t, err)
	defer dbc.Close()
	f.Library, err = New(t.Context(), dbc, []MusicFolder{{"music", f.TmpDir()}}, nil)
	require.NoError(t, err)
	_, err = f.Changes(t.Context(), 1, page.Revision)
	require.ErrorIs(t, err, ErrReset)
	_, err = f.Changes(t.Context(), 1, c.revision)
	require.NoError(t, err)
}

func TestChangesUndone(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	c := f.newClient(1)
	_, track := f.track(0, 0, 0)
	f.exec(`UPDATE tracks SET tag_title='one' WHERE id=?`, track)
	f.changes()

	f.exec(`UPDATE tracks SET tag_title='two' WHERE id=?`, track)
	c.catchUp()
	late := &client{f: f, userID: 1}
	late.load(true)
	f.exec(`UPDATE tracks SET tag_title='one' WHERE id=?`, track)

	c.requireUpToDate()
	late.requireUpToDate()
}

func TestFileReused(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	first, err := f.File(t.Context(), 1)
	require.NoError(t, err)
	get := func() bool {
		file, err := f.File(t.Context(), 1)
		require.NoError(t, err)
		return &file[0] == &first[0]
	}
	require.True(t, get())
	f.exec(`UPDATE tracks SET tag_title='title'`)
	require.True(t, get())
	f.newClient(1).requireUpToDate()
	f.exec(`UPDATE library_state SET revision=revision+?`, maxFileAge)
	require.False(t, get())
}

func TestReset(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	c := f.newClient(1)
	c.requireUpToDate()
	for _, revision := range []string{"", "1", ".", "other.1.1",
		f.generation, f.generation + ".1", f.generation + ".1.x", f.generation + ".1.-1", f.generation + ".1.999",
		f.generation + ".1.1.", f.generation + ".1.1.999", f.generation + ".1.2.1", f.generation + ".1.1.1.1",
		f.token(2, 1),
	} {
		(&client{f: f, userID: 1, revision: revision}).requireReset()
	}

	// a restart is fine
	f.restart()
	f.exec(`UPDATE tracks SET tag_title='title'`)
	c.requireUpToDate()

	// going back to an older copy of the database, from when it had fewer revisions, isn't
	f.exec(`UPDATE tracks SET tag_title='other title'`)
	old := *c
	c.requireUpToDate()
	f.exec(`UPDATE library_state SET revision=revision-1`)
	f.restart()
	f.exec(`UPDATE tracks SET tag_title='third title'`)
	require.NoError(t, f.Sync(t.Context()))
	c.requireReset()
	old.catchUp()

	// and neither is another configuration, which can also add rows that weren't there before
	c = f.newClient(1)
	f.exec(`DELETE FROM library_rows WHERE kind=?`, al)
	lib, err := New(t.Context(), f.DB(), []MusicFolder{{"renamed", f.TmpDir()}}, nil)
	require.NoError(t, err)
	f.Library = lib
	c.requireReset()
	require.Len(t, f.changes(), 9+3+27)
}

func TestTrim(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	before := f.newClient(1)
	album, track := f.track(0, 0, 0)
	f.exec(`DELETE FROM tracks WHERE id=?`, track)
	require.NoError(t, f.Sync(t.Context()))
	after := f.newClient(1)

	addRows := func(n int) {
		f.exec(`INSERT INTO tracks (album_id, filename)
			WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) SELECT ?, 'new-'||(SELECT max(id) FROM tracks)||'-'||i FROM n`, n, album)
		require.NoError(t, f.Sync(t.Context()))
	}
	removed := func() int { return f.id(`SELECT count(*) FROM library_rows WHERE body IS NULL`) }

	// the album counts too, and so does the removed song for those who still have it
	addRows(maxChanges - 3)
	f.restart()
	require.Equal(t, 1, removed())
	stale := *before
	stale.requireUpToDate()
	after.requireUpToDate()

	addRows(2)
	f.restart()
	require.Zero(t, removed())
	after.requireUpToDate()
	before.requireReset()

	generations := func() int { return f.id(`SELECT count(*) FROM library_generations`) }
	require.Equal(t, 3, generations())
	addRows(2 * maxChanges)
	f.restart()
	require.Equal(t, 2, generations()) // where the oldest changes are from, and now
}

func TestRelations(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	_, one := f.track(0, 0, 0)
	_, two := f.track(1, 1, 1)
	f.exec(`INSERT INTO song_links (from_id, to_id, type) VALUES (?, ?, 'samples')`, one, two)
	c := f.newClient(1)
	c.requireUpToDate()
	id := fmt.Sprintf("re-%d", f.id(`SELECT id FROM song_links`))
	require.Equal(t, map[string]map[string]any{
		id: {"id": id, "from": fmt.Sprintf("tr-%d", one), "type": "samples", "to": fmt.Sprintf("tr-%d", two)},
	}, c.tables["relations"])

	f.exec(`INSERT INTO song_links (from_id, to_id, type) VALUES (?, ?, 'cover_of')`, two, one)
	c.requireUpToDate()
	require.Len(t, c.tables["relations"], 2)

	f.exec(`DELETE FROM tracks WHERE id=?`, two)
	c.requireUpToDate()
	require.Empty(t, c.tables["relations"])
}

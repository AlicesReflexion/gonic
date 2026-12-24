package library

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.senan.xyz/wrtag/tags/normtag"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/mockfs"
	"go.senan.xyz/gonic/scrobble"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

const (
	al   = db.LibraryAlbum
	ar   = db.LibraryArtist
	tr   = db.LibrarySong
	ge   = db.LibraryGenre
	usAl = db.LibraryUserAlbum
	usAr = db.LibraryUserArtist
	usTr = db.LibraryUserSong
)

type fixture struct {
	*mockfs.MockFS
	*Library
	t    *testing.T
	last int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	f := &fixture{MockFS: m, t: t}
	f.restart()
	f.changes()
	return f
}

func (f *fixture) restart() {
	f.t.Helper()
	var err error
	f.Library, err = New(f.t.Context(), f.DB(), []MusicFolder{{"music", f.TmpDir()}}, scrobble.NewQueue(f.DB(), nil))
	require.NoError(f.t, err)
}

// changes returns what changed since the last call, in the order of its revisions
func (f *fixture) changes() []string {
	f.t.Helper()
	require.NoError(f.t, f.Sync(f.t.Context()))
	var changed []struct {
		Kind, UserID, ID, Revision int
		Body                       []byte
	}
	require.NoError(f.t, f.DB().Raw(`SELECT * FROM library_rows WHERE revision > ? ORDER BY revision`, f.last).Scan(&changed).Error)
	var ret []string
	for _, c := range changed {
		require.Greater(f.t, c.Revision, f.last)
		f.last = c.Revision
		change := key(db.LibraryKind(c.Kind), c.UserID, c.ID)
		if c.Body == nil {
			change = "-" + change
		}
		ret = append(ret, change)
	}
	return ret
}

func key(kind db.LibraryKind, userID, id int) string {
	return fmt.Sprintf("%d/%d/%d", kind, userID, id)
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	require.NoError(f.t, f.DB().Exec(query, args...).Error)
}

func (f *fixture) id(query string, args ...any) int {
	f.t.Helper()
	var id int
	require.NoError(f.t, f.DB().DB.DB().QueryRow(query, args...).Scan(&id))
	return id
}

func (f *fixture) track(artist, album, track int) (albumID, trackID int) {
	f.t.Helper()
	const from = ` FROM tracks JOIN albums ON albums.id=tracks.album_id WHERE left_path=? AND right_path=? AND filename=?`
	args := []any{fmt.Sprintf("artist-%d%c", artist, filepath.Separator), fmt.Sprintf("album-%d", album), fmt.Sprintf("track-%d.flac", track)}
	return f.id("SELECT albums.id"+from, args...), f.id("SELECT tracks.id"+from, args...)
}

func TestSyncFirst(t *testing.T) {
	t.Parallel()

	m := mockfs.New(t)
	m.AddItems()
	m.ScanAndClean()
	f := &fixture{MockFS: m, t: t}
	f.restart()
	// folders without songs are not albums
	require.Len(t, f.changes(), 9+3+27)
	require.Empty(t, f.changes())
}

func TestSyncUnchanged(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.ScanAndClean()
	require.Empty(t, f.changes())

	st := f.FullScanAndClean() // deletes and inserts credits, genres, ...
	require.Equal(t, 27, st.SeenTracksNew())
	require.NotZero(t, f.id(`SELECT count(*) FROM library_dirty`))
	require.Empty(t, f.changes())

	for _, table := range []string{"albums", "artists", "tracks"} {
		f.exec(`UPDATE ` + table + ` SET id=id`)
	}
	require.Empty(t, f.changes())
}

func TestSyncTags(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	album, track := f.track(0, 1, 2)
	f.SetTrack("artist-0/album-1/track-2.flac", func(info *mockfs.TagInfo) {
		normtag.Set(info.Tags, normtag.Title, "other title")
	})
	f.ScanAndClean()
	require.Equal(t, []string{key(tr, 0, track)}, f.changes())

	// the length counts for the album, and there is a new genre
	f.SetTrack("artist-0/album-1/track-2.flac", func(info *mockfs.TagInfo) {
		normtag.Set(info.Tags, normtag.Genre, "genre")
		info.Length = time.Minute
	})
	f.ScanAndClean()
	genre := f.id(`SELECT id FROM genres WHERE name='genre'`)
	require.ElementsMatch(t, []string{key(tr, 0, track), key(al, 0, album), key(ge, 0, genre)}, f.changes())

	f.SetTrack("artist-0/album-1/track-2.flac", func(info *mockfs.TagInfo) {
		normtag.Set(info.Tags, normtag.Genre, "")
		normtag.Set(info.Tags, normtag.Artist, "artist-1", "someone new")
	})
	f.ScanAndClean()
	artist := f.id(`SELECT id FROM artists WHERE name='someone new'`)
	require.ElementsMatch(t, []string{key(tr, 0, track), key(ar, 0, artist), "-" + key(ge, 0, genre)}, f.changes())
}

func TestSyncRemoved(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.exec(`INSERT INTO track_stars (user_id, track_id, star_date) SELECT 1, id, ? FROM tracks`, time.Now())
	require.Len(t, f.changes(), 27)

	album, track := f.track(2, 2, 0)
	f.RemoveAll("artist-2/album-2/track-0.flac")
	f.ScanAndClean()
	require.ElementsMatch(t, []string{"-" + key(tr, 0, track), "-" + key(usTr, 1, track), key(al, 0, album)}, f.changes())

	f.RemoveAll("artist-2")
	f.ScanAndClean()
	changed := f.changes()
	require.Len(t, changed, 1+3+2*8) // the artist, albums, and songs with their stars
	for _, c := range changed {
		require.Equal(t, "-", c[:1])
	}

	// removed again is not a change
	f.exec(`INSERT INTO library_dirty SELECT kind, user_id, id FROM library_rows WHERE body IS NULL`)
	require.Empty(t, f.changes())
}

func TestSyncArtistCover(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	album, _ := f.track(1, 1, 1)
	artist := f.id(`SELECT id FROM artists WHERE name='artist-1'`)

	// the artist falls back to the cover of an album
	f.exec(`UPDATE albums SET cover='cover.jpg' WHERE id=?`, album)
	require.Equal(t, []string{key(al, 0, album), key(ar, 0, artist)}, f.changes())

	f.exec(`INSERT INTO artist_infos (id, image_url) VALUES (?, 'http://image')`, artist)
	require.Equal(t, []string{key(ar, 0, artist)}, f.changes())
	f.exec(`UPDATE artist_infos SET last_fm_biography='bio', updated_at=?`, time.Now())
	require.Zero(t, f.id(`SELECT count(*) FROM library_dirty`))
	f.exec(`UPDATE artist_infos SET image_url=''`)
	require.Equal(t, []string{key(ar, 0, artist)}, f.changes())

	// and to the newest one
	newer, track := f.track(1, 2, 0)
	f.exec(`UPDATE albums SET cover='cover.jpg', tag_year=2050 WHERE id=?`, newer)
	require.Equal(t, []string{key(al, 0, newer), key(ar, 0, artist)}, f.changes())
	f.exec(`UPDATE albums SET tag_year=2000 WHERE id=?`, newer)
	require.Equal(t, []string{key(al, 0, newer), key(ar, 0, artist)}, f.changes())

	// songs count too for artists without albums
	guest := f.id(`INSERT INTO artists (name) VALUES ('guest') RETURNING id`)
	f.exec(`INSERT INTO track_credits (track_id, artist_id, role) VALUES (?, ?, 'artist')`, track, guest)
	f.changes()
	without, _ := f.track(2, 0, 0)
	f.exec(`UPDATE tracks SET album_id=?, filename='moved.flac' WHERE id=?`, without, track)
	require.Contains(t, f.changes(), key(ar, 0, guest))
}

func TestSyncInfinity(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	_, track := f.track(0, 0, 0)
	f.exec(`UPDATE tracks SET replay_gain_track_gain=-9e999, replay_gain_track_peak=1e300, replay_gain_album_peak=0.5 WHERE id=?`, track)
	require.Equal(t, []string{key(tr, 0, track)}, f.changes())
	var body string
	require.NoError(t, f.db.QueryRow(`SELECT body FROM library_rows WHERE kind=? AND id=?`, tr, track).Scan(&body))
	require.Equal(t, []string{"null", "null", "0", "0.5"}, strings.Split(body, "\n")[len(strings.Split(body, "\n"))-4:])
}

func TestSyncRelated(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	album, track := f.track(1, 1, 1)
	f.exec(`INSERT INTO album_infos (id, last_fm_genres) VALUES (?, 'a;b')`, album)
	require.Equal(t, []string{key(al, 0, album)}, f.changes())
	f.exec(`UPDATE album_infos SET last_fm_notes='notes'`)
	require.Empty(t, f.changes())
	other, _ := f.track(2, 2, 2)
	f.exec(`UPDATE album_infos SET id=?`, other)
	require.ElementsMatch(t, []string{key(al, 0, album), key(al, 0, other)}, f.changes())
	f.exec(`INSERT INTO album_labels (album_id, label) VALUES (?, 'label')`, album)
	require.Equal(t, []string{key(al, 0, album)}, f.changes())
	f.exec(`INSERT INTO album_disc_titles (album_id, disc_number, title) VALUES (?, 1, 'title')`, album)
	require.Equal(t, []string{key(al, 0, album)}, f.changes())

	f.exec(`INSERT INTO genres (id, name) VALUES (5, 'genre')`)
	f.exec(`INSERT INTO album_genres (album_id, genre_id) VALUES (?, 5)`, album)
	f.exec(`INSERT INTO track_genres (track_id, genre_id) VALUES (?, 5)`, track)
	all := []string{key(al, 0, album), key(tr, 0, track), key(ge, 0, 5)}
	require.Equal(t, all, f.changes())
	f.exec(`UPDATE genres SET name='other genre'`)
	require.Equal(t, all, f.changes())
}

func TestSyncUserData(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.exec(`INSERT INTO users (id, name, password) VALUES (2, 'other', 'other')`)
	album, track := f.track(1, 1, 1)
	artist := f.id(`SELECT id FROM artists WHERE name='artist-1'`)

	for _, tt := range []struct {
		table, column string
		kind          db.LibraryKind
		id            int
	}{
		{"album", "album_id", usAl, album},
		{"artist", "artist_id", usAr, artist},
		{"track", "track_id", usTr, track},
	} {
		// a second upsert in a row finds the row marked already
		for rating := range 3 {
			f.exec(fmt.Sprintf(`INSERT INTO %s_ratings (user_id, %s, rating) VALUES (2, ?, ?)
				ON CONFLICT DO UPDATE SET rating=excluded.rating`, tt.table, tt.column), tt.id, rating+1)
			f.exec(fmt.Sprintf(`REPLACE INTO %s_ratings (user_id, %s, rating) VALUES (2, ?, ?)`, tt.table, tt.column), tt.id, rating+1)
		}
		require.Equal(t, []string{key(tt.kind, 2, tt.id)}, f.changes())
		f.exec(fmt.Sprintf(`INSERT INTO %s_stars (user_id, %s, star_date) VALUES (1, ?, ?)`, tt.table, tt.column), tt.id, time.Now())
		require.Equal(t, []string{key(tt.kind, 1, tt.id)}, f.changes())
		f.exec(fmt.Sprintf(`DELETE FROM %s_ratings`, tt.table))
		require.Equal(t, []string{"-" + key(tt.kind, 2, tt.id)}, f.changes())
	}

	f.exec(`INSERT INTO track_plays (user_id, track_id, time, count, length) VALUES (2, ?, ?, 1, 100)`, track, time.Now())
	require.Equal(t, []string{key(usTr, 2, track)}, f.changes())
	f.exec(`UPDATE track_plays SET user_id=1`)
	require.Equal(t, []string{key(usTr, 1, track), "-" + key(usTr, 2, track)}, f.changes())
	f.exec(`DELETE FROM users WHERE id=1`)
	require.ElementsMatch(t, []string{"-" + key(usAl, 1, album), "-" + key(usAr, 1, artist), "-" + key(usTr, 1, track)}, f.changes())
}

func TestSyncChunks(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	album, _ := f.track(0, 0, 0)
	for i := range 2*syncChunk + 1 {
		f.exec(`INSERT INTO tracks (album_id, filename) VALUES (?, ?)`, album, fmt.Sprint(i))
	}
	require.Len(t, f.changes(), 2*syncChunk+2)
}

package scanner_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/mockfs"
	"go.senan.xyz/gonic/scanner"
	"go.senan.xyz/wrtag/tags/normtag"
)

func TestManualGenres(t *testing.T) {
	t.Parallel()
	m := mockfs.New(t)

	const freeJazz, europeanFreeJazz, krautrock = 468, 32803, 58

	setGenre := func(track, genre string) {
		m.SetTrack("artist-0/album-0/"+track, func(tags *mockfs.TagInfo) {
			normtag.Set(tags.Tags, normtag.Genre, genre)
		})
	}
	var album db.Album
	getAlbum := func() {
		require.NoError(t, m.DB().Where("left_path=? AND right_path=?", "artist-0/", "album-0").Find(&album).Error)
	}
	setManual := func(rymIDs ...int) {
		t.Helper()
		scannr := scanner.New(nil, m.DB(), nil, nil, "", false, nil)
		require.NoError(t, m.DB().Transaction(func(tx *db.DB) error {
			return scannr.SetManualGenres(tx, album.ID, rymIDs)
		}))
	}
	names := func(from string, args ...any) string {
		var ret string
		require.NoError(t, m.DB().Raw(`SELECT coalesce(group_concat(name||iif(manual, '!', '')||iif(inherited, '*', ''), ';'
			ORDER BY inherited, manual DESC, name), '') FROM genres JOIN `+from, args...).Row().Scan(&ret))
		return ret
	}
	requireGenres := func(wantAlbum string, wantTracks map[string]string) {
		t.Helper()
		require.Equal(t, wantAlbum, names(`album_genres ON genre_id=genres.id WHERE album_id=?`, album.ID))
		for track, want := range wantTracks {
			require.Equal(t, want, names(`track_genres ON genre_id=genres.id JOIN tracks ON tracks.id=track_id
				WHERE album_id=? AND filename=?`, album.ID, track), track)
		}
	}

	m.AddItems()
	setGenre("track-0.flac", "Jazz")
	setGenre("track-1.flac", "something else")
	m.ScanAndClean()
	getAlbum()
	requireGenres("Jazz", map[string]string{"track-0.flac": "Jazz", "track-1.flac": "something else", "track-2.flac": ""})

	// what the tags say is still there
	setManual(europeanFreeJazz)
	afterPick := map[string]string{
		"track-0.flac": "European Free Jazz!;Jazz;Avant-Garde Jazz*;Free Jazz*",
		"track-1.flac": "European Free Jazz!;something else;Avant-Garde Jazz*;Free Jazz*;Jazz*",
		"track-2.flac": "European Free Jazz!;Avant-Garde Jazz*;Free Jazz*;Jazz*",
	}
	requireGenres(afterPick["track-0.flac"], afterPick)

	// scans keep it, also for new songs
	m.FullScanAndClean()
	requireGenres(afterPick["track-0.flac"], afterPick)
	setGenre("track-3.flac", "")
	setGenre("track-0.flac", "free jazz;Rock")
	m.ScanAndClean()
	requireGenres("European Free Jazz!;Free Jazz;Rock;Avant-Garde Jazz*;Jazz*", map[string]string{
		"track-1.flac": afterPick["track-1.flac"],
		"track-3.flac": afterPick["track-2.flac"],
	})

	// picking what the tags have too doesn't give it twice
	setManual(freeJazz, krautrock)
	requireGenres("Free Jazz!;Krautrock!;Rock;Avant-Garde Jazz*;Jazz*", nil)

	// and it stays when it isn't picked anymore
	setManual(krautrock)
	requireGenres("Krautrock!;Free Jazz;Rock;Avant-Garde Jazz*;Jazz*", map[string]string{
		"track-0.flac": "Krautrock!;Free Jazz;Rock;Avant-Garde Jazz*;Jazz*",
		"track-1.flac": "Krautrock!;something else",
	})
	m.FullScanAndClean()
	setManual(freeJazz, krautrock)
	m.FullScanAndClean()
	setManual(krautrock)
	requireGenres("Krautrock!;Free Jazz;Rock;Avant-Garde Jazz*;Jazz*", map[string]string{"track-1.flac": "Krautrock!;something else"})
	setManual(freeJazz, krautrock)

	// the album comes back in the same folder
	m.RemoveAll("artist-0/album-0")
	require.NoError(t, os.MkdirAll(filepath.Join(m.TmpDir(), "artist-0/album-0"), os.ModePerm))
	m.ScanAndClean()
	requireGenres("Free Jazz!;Krautrock!", nil)
	setGenre("track-0.flac", "something else")
	m.ScanAndClean()
	getAlbum()
	requireGenres("Free Jazz!;Krautrock!;something else;Avant-Garde Jazz*;Jazz*", nil)

	// nothing is left of what was only there because of an admin
	setManual()
	requireGenres("something else", map[string]string{"track-0.flac": "something else"})
	var genres []string
	require.NoError(t, m.DB().Model(db.Genre{}).Pluck("name", &genres).Error)
	require.Equal(t, []string{"something else"}, genres)

	require.ErrorIs(t, scanner.New(nil, m.DB(), nil, nil, "", false, nil).SetManualGenres(m.DB(), album.ID, []int{1}), scanner.ErrUnknownGenre)
}

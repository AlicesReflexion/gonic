package ctrlsubsonic

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/infocache/albuminfocache"
	"go.senan.xyz/gonic/lastfm"
	"go.senan.xyz/gonic/lastfm/mockclient"
	"go.senan.xyz/gonic/mockfs"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
	"go.senan.xyz/wrtag/tags/normtag"
)

func TestArtistSortName(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const name = "相対性理論"
	const sortName = "Soutaisei Riron"
	const path = "m-0/sort/album/track.flac"
	f.m.SetTrack(path, func(info *mockfs.TagInfo) {
		normtag.Set(info.Tags, normtag.AlbumArtist, name)
		normtag.Set(info.Tags, normtag.Artist, name)
		normtag.Set(info.Tags, normtag.Album, "Sorted")
		normtag.Set(info.Tags, "ALBUMARTISTSORT", sortName)
		normtag.Set(info.Tags, "ARTISTSORT", "Alternate")
	})
	f.m.SetTrack("m-0/other/album/track.flac", func(info *mockfs.TagInfo) {
		normtag.Set(info.Tags, normtag.Artist, "Ólafur")
		normtag.Set(info.Tags, normtag.Album, "Untagged")
	})
	f.m.SetTrack("m-0/other/another/track.flac", func(info *mockfs.TagInfo) {
		normtag.Set(info.Tags, normtag.Artist, "Edith")
		normtag.Set(info.Tags, "ARTISTSORT", "Édith")
	})
	f.m.ScanAndClean()

	_, req := makeHTTPMock(url.Values{}, f.admin)
	resp := f.contr.ServeGetArtists(req)
	require.Nil(t, resp.Error)
	var letters []string
	for _, group := range resp.Artists.List {
		letters = append(letters, group.Name)
	}
	require.Equal(t, []string{"a", "e", "o", "s", "v"}, letters)
	require.Equal(t, "Édith", resp.Artists.List[1].Artists[0].SortName)
	index := resp.Artists.List[slices.Index(letters, "s")]
	require.Len(t, index.Artists, 1)
	artist := index.Artists[0]
	require.Equal(t, name, artist.Name)
	require.Equal(t, sortName, artist.SortName)
	body, err := json.Marshal(artist)
	require.NoError(t, err)
	require.Contains(t, string(body), `"sortName":"Soutaisei Riron"`)
	body, err = xml.Marshal(artist)
	require.NoError(t, err)
	require.Contains(t, string(body), `sortName="Soutaisei Riron"`)

	_, req = makeHTTPMock(url.Values{"type": {"alphabeticalByArtist"}, "size": {"50"}}, f.admin)
	albums := f.contr.ServeGetAlbumListTwo(req)
	require.Nil(t, albums.Error)
	var titles []string
	for _, album := range albums.AlbumsTwo.List {
		titles = append(titles, album.Title)
	}
	require.Greater(t, slices.Index(titles, "Sorted"), slices.Index(titles, "Untagged"))
	require.Less(t, slices.Index(titles, "Sorted"), slices.Index(titles, "comp"))

	_, req = makeHTTPMock(url.Values{"id": {artist.ID.String()}}, f.admin)
	for _, tc := range []struct{ remove, want string }{
		{"ALBUMARTISTSORT", "Alternate"},
		{"ARTISTSORT", ""},
	} {
		f.m.SetTrack(path, func(info *mockfs.TagInfo) { delete(info.Tags, tc.remove) })
		f.m.ScanAndClean()
		resp := f.contr.ServeGetArtist(req)
		require.Nil(t, resp.Error)
		require.Equal(t, tc.want, resp.Artist.SortName)
	}
}

func TestGetArtists(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.run(t, f.contr.ServeGetArtists, f.admin,
		query{url.Values{}, "no_args", false},
		query{url.Values{"musicFolderId": {"0"}}, "music_folder_0", false},
		query{url.Values{"musicFolderId": {"1"}}, "music_folder_1", false},
	)
}

func TestGetArtist(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.run(t, f.contr.ServeGetArtist, f.admin,
		query{url.Values{"id": {f.artistA.SID().String()}}, "artist_a_multi_role", false},
		query{url.Values{"id": {f.artistB.SID().String()}}, "artist_b", false},
		// artist-x has track credits but no album credits -- exercises the
		// appearances UNION half
		query{url.Values{"id": {f.artistX.SID().String()}}, "artist_x_track_only", false},
		query{url.Values{"id": {f.artistC.SID().String()}}, "artist_c_unicode", false},
	)
}

func TestGetAlbum(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.run(t, f.contr.ServeGetAlbum, f.admin,
		query{url.Values{"id": {f.albumAA.SID().String()}}, "album_aa_starred_rated", false},
		query{url.Values{"id": {f.albumAB.SID().String()}}, "album_ab_multi_disc_contributors", false},
		query{url.Values{"id": {f.albumCollab.SID().String()}}, "album_collab_credit_as", false},
		query{url.Values{"id": {f.albumSplit.SID().String()}}, "album_split_multi_no_credit", false},
		query{url.Values{"id": {f.albumVA.SID().String()}}, "album_va_compilation", false},
		query{url.Values{"id": {f.albumEmpty.SID().String()}}, "album_empty_zero_tracks", false},
		// DSub suppresses the contributors list
		query{url.Values{"id": {f.albumAB.SID().String()}, "c": {"DSub"}}, "album_ab_dsub_no_contributors", false},
	)
}

func TestGetAlbumListTwo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.run(t, f.contr.ServeGetAlbumListTwo, f.admin,
		query{url.Values{"type": {"alphabeticalByArtist"}, "size": {"50"}}, "alpha_artist", false},
		query{url.Values{"type": {"alphabeticalByName"}, "size": {"50"}}, "alpha_name", false},
		query{url.Values{"type": {"byYear"}, "fromYear": {"2018"}, "toYear": {"2021"}, "size": {"50"}}, "by_year", false},
		// DSub sometimes inverts the range -- handler should still accept it
		query{url.Values{"type": {"byYear"}, "fromYear": {"2021"}, "toYear": {"2018"}, "size": {"50"}}, "by_year_inverted", false},
		query{url.Values{"type": {"byGenre"}, "genre": {"Rock"}, "size": {"50"}}, "by_genre_rock", false},
		query{url.Values{"type": {"byGenre"}, "genre": {"Jazz"}, "size": {"50"}}, "by_genre_jazz", false},
		query{url.Values{"type": {"frequent"}, "size": {"50"}}, "frequent", false},
		query{url.Values{"type": {"newest"}, "size": {"50"}}, "newest", false},
		query{url.Values{"type": {"random"}, "size": {"50"}}, "random", true},
		query{url.Values{"type": {"recent"}, "size": {"50"}}, "recent", false},
		query{url.Values{"type": {"starred"}, "size": {"50"}}, "starred_admin", false},
		query{url.Values{"type": {"highest"}, "size": {"50"}}, "highest_admin", false},
		// folder filter stacked on a join-heavy type -- verifies WithAlbumRootDir
		// composes correctly after the type-specific joins
		query{url.Values{"type": {"alphabeticalByArtist"}, "musicFolderId": {"0"}, "size": {"50"}}, "alpha_artist_folder_0", false},
		query{url.Values{"type": {"alphabeticalByArtist"}, "musicFolderId": {"1"}, "size": {"50"}}, "alpha_artist_folder_1", false},
		query{url.Values{"type": {"garbage"}}, "unknown_type", false},
	)
	// alt has divergent stars/ratings -- different output proves user_id scoping
	f.run(t, f.contr.ServeGetAlbumListTwo, f.alt,
		query{url.Values{"type": {"starred"}, "size": {"50"}}, "starred_alt", false},
		query{url.Values{"type": {"highest"}, "size": {"50"}}, "highest_alt", false},
	)
}

func TestSearchThree(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.run(t, f.contr.ServeSearchThree, f.admin,
		query{url.Values{"query": {"album"}}, "q_album", false},
		query{url.Values{"query": {"artist"}}, "q_artist", false},
		query{url.Values{"query": {"track"}}, "q_track", false},
		query{url.Values{"query": {"\"\""}}, "q_empty_all", false},
		// UUID query takes the tag_brainz_id branch instead of fuzzy LIKE
		query{url.Values{"query": {"00000000-0000-0000-0000-0000000000aa"}}, "q_uuid_album", false},
		query{url.Values{"query": {"album"}, "musicFolderId": {"1"}}, "q_album_folder_1", false},
		// trailing * is treated as a prefix wildcard (iSub and similar clients)
		query{url.Values{"query": {"albu*"}}, "q_prefix_albu", false},
		query{url.Values{"query": {"artist-*"}}, "q_prefix_artist", false},
	)
}

func TestGetStarredTwo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.run(t, f.contr.ServeGetStarredTwo, f.admin,
		query{url.Values{}, "admin", false},
		query{url.Values{"musicFolderId": {"0"}}, "admin_folder_0", false},
		query{url.Values{"musicFolderId": {"1"}}, "admin_folder_1", false},
	)
	f.run(t, f.contr.ServeGetStarredTwo, f.alt,
		query{url.Values{}, "alt", false},
	)
}

func TestGetGenres(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.run(t, f.contr.ServeGetGenres, f.admin,
		query{url.Values{}, "all", false},
	)
}

func TestGetSongsByGenre(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.run(t, f.contr.ServeGetSongsByGenre, f.admin,
		query{url.Values{"genre": {"Rock"}, "count": {"50"}}, "rock", false},
		query{url.Values{"genre": {"Jazz"}, "count": {"50"}}, "jazz", false},
		query{url.Values{"genre": {"Pop"}, "count": {"50"}}, "pop", false},
		query{url.Values{"genre": {"Rock"}, "count": {"50"}, "musicFolderId": {"1"}}, "rock_folder_1", false},
	)
}

func TestGetAlbumInfoTwo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.run(t, f.contr.ServeGetAlbumInfoTwo, f.admin,
		query{url.Values{"id": {f.albumAA.SID().String()}}, "album_aa", false},
	)
}

func TestGetArtistInfoTwo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.run(t, f.contr.ServeGetArtistInfoTwo, f.admin,
		query{url.Values{"id": {f.artistA.SID().String()}}, "artist_a", false},
		// includeNotPresent surfaces lastfm-similar artists that aren't in the
		// local DB as stubs (LEFT JOIN branch of ArtistWithRolesAndAlbumCount)
		query{url.Values{"id": {f.artistA.SID().String()}, "includeNotPresent": {"true"}}, "artist_a_incl_not_present", false},
	)
}

func TestGetAlbumAsyncLastFMGenres(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var closeOnce sync.Once
	openRelease := func() { closeOnce.Do(func() { close(release) }) }
	t.Cleanup(openRelease)

	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<lfm status="ok"><album><tags><tag><name>Euro House</name></tag><tag><name>rock</name></tag></tags></album></lfm>`)
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)

	cache := albuminfocache.New(f.contr.dbc, client, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- cache.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	f.contr.lastFMClient = client
	f.contr.albumInfoCache = cache

	// Seed a stale cached AlbumInfo row for albumAA.
	staleAt := time.Now().Add(-31 * 24 * time.Hour)
	require.NoError(t, f.contr.dbc.Save(&db.AlbumInfo{
		ID:           f.albumAA.ID,
		LastFMGenres: "Synth-pop; ;Rock",
	}).Error)
	require.NoError(t, f.contr.dbc.Model(&db.AlbumInfo{}).Where("id=?", f.albumAA.ID).UpdateColumn("updated_at", staleAt).Error)

	parseGenres := func(raw string) (string, []string) {
		var resp struct {
			SubsonicResponse struct {
				Album struct {
					Genre  string `json:"genre"`
					Genres []struct {
						Name string `json:"name"`
					} `json:"genres"`
				} `json:"album"`
			} `json:"subsonic-response"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &resp))
		names := make([]string, 0, len(resp.SubsonicResponse.Album.Genres))
		for _, g := range resp.SubsonicResponse.Album.Genres {
			names = append(names, g.Name)
		}
		return resp.SubsonicResponse.Album.Genre, names
	}

	// Stale album returns cached genres immediately while upstream is blocked.
	genre, genres := parseGenres(f.query(t, f.contr.ServeGetAlbum, f.admin, url.Values{"id": {f.albumAA.SID().String()}}))
	require.Equal(t, "Synth-pop", genre)
	require.Equal(t, []string{"Synth-pop", "Rock", "Pop"}, genres)
	<-started

	// Cold album (no AlbumInfo row) also returns immediately with local file genres while blocked.
	coldGenre, coldGenres := parseGenres(f.query(t, f.contr.ServeGetAlbum, f.admin, url.Values{"id": {f.albumAB.SID().String()}}))
	require.NotEmpty(t, coldGenre)
	require.NotContains(t, coldGenres, "Euro House")

	// Unblock upstream so async refreshes finish.
	openRelease()

	require.Eventually(t, func() bool {
		g, gs := parseGenres(f.query(t, f.contr.ServeGetAlbum, f.admin, url.Values{"id": {f.albumAA.SID().String()}}))
		return g == "Euro House" && len(gs) == 3 && gs[0] == "Euro House" && gs[1] == "rock" && gs[2] == "Pop"
	}, 2*time.Second, 15*time.Millisecond)

	require.Eventually(t, func() bool {
		g, _ := parseGenres(f.query(t, f.contr.ServeGetAlbum, f.admin, url.Values{"id": {f.albumAB.SID().String()}}))
		return g == "Euro House"
	}, 2*time.Second, 15*time.Millisecond)

	// what an admin picked counts more than what people on Last.fm say
	require.NoError(t, f.contr.dbc.Exec(`UPDATE album_genres SET manual=1 WHERE album_id=?`, f.albumAA.ID).Error)
	genre, genres = parseGenres(f.query(t, f.contr.ServeGetAlbum, f.admin, url.Values{"id": {f.albumAA.SID().String()}}))
	require.Equal(t, "Rock", genre)
	require.Equal(t, []string{"Rock", "Pop"}, genres)
}

func TestMergeAlbumGenres(t *testing.T) {
	t.Parallel()

	// Blank/whitespace-only extra tags leave album genres untouched without panicking.
	alb := &spec.Album{
		Genre:  "Rock",
		Genres: []*spec.GenreRef{{Name: "Rock"}, nil, {Name: "Pop"}},
	}
	mergeAlbumGenres(alb, []string{"", "   "})
	require.Equal(t, "Rock", alb.Genre)
	require.Len(t, alb.Genres, 3)

	// Deduplicates case-insensitively, skips nils, puts Last.fm tags first and preserves local genres.
	mergeAlbumGenres(alb, []string{" Synth-pop ", "synth-pop", "rock", ""})
	require.Equal(t, "Synth-pop", alb.Genre)
	require.Equal(t, []*spec.GenreRef{{Name: "Synth-pop"}, {Name: "rock"}, {Name: "Pop"}}, alb.Genres)
}

func TestGetAlbumSkipsUnconfiguredLastFMAndAlbumInfoKeepsLocalMBID(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	// 1) Unconfigured Last.fm client skips GetCachedAndRefresh completely.
	var unconfCalls atomic.Int32
	unconfClient := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			unconfCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}),
		func() (string, string, string, error) { return "", "", "", lastfm.ErrNotConfigured },
	)
	f.contr.lastFMClient = unconfClient
	f.contr.albumInfoCache = albuminfocache.New(f.contr.dbc, unconfClient, nil)
	_ = f.query(t, f.contr.ServeGetAlbum, f.admin, url.Values{"id": {f.albumAB.SID().String()}})
	require.Equal(t, int32(0), unconfCalls.Load())

	// 2) ServeGetAlbumInfoTwo preserves local TagBrainzID even when GetOrLookup fails.
	const localMBID = "22222222-2222-2222-2222-222222222222"
	f.albumAB.TagBrainzID = localMBID
	require.NoError(t, f.contr.dbc.Save(&f.albumAB).Error)

	failClient := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}),
		func() (string, string, string, error) { return "key", "secret", "", nil },
	)
	f.contr.lastFMClient = failClient
	f.contr.albumInfoCache = albuminfocache.New(f.contr.dbc, failClient, nil)

	raw := f.query(t, f.contr.ServeGetAlbumInfoTwo, f.admin, url.Values{"id": {f.albumAB.SID().String()}})
	var resp struct {
		SubsonicResponse struct {
			AlbumInfo struct {
				MusicBrainzID string `json:"musicBrainzId"`
			} `json:"albumInfo"`
		} `json:"subsonic-response"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &resp))
	require.Equal(t, localMBID, resp.SubsonicResponse.AlbumInfo.MusicBrainzID)
}

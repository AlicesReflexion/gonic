package ctrladmin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/classical"
	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/relations"
	"go.senan.xyz/gonic/server/ctrladmin/adminui"
)

func testClassical(dbc *db.DB) *classical.Finder {
	return classical.New(dbc, nil, relations.New(dbc, nil, nil), func() bool { return false })
}

func TestComposers(t *testing.T) {
	t.Parallel()

	controller := newAlbumFilesTestController(t)
	dbc := controller.dbc
	exec := func(query string) {
		t.Helper()
		require.NoError(t, dbc.Exec(query).Error)
	}
	page := func(handler handlerAdmin) string {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req = req.WithContext(context.WithValue(req.Context(), CtxUser, &db.User{Name: "user", IsAdmin: true}))
		rec := httptest.NewRecorder()
		respHandler(adminui.TemplatesFS, func(path string) string { return path })(handler).ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return strings.Join(strings.Fields(rec.Body.String()), " ")
	}
	post := func(handler handlerAdmin, query string, form url.Values) *Response {
		req := httptest.NewRequest(http.MethodPost, "/?"+query, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return handler(req)
	}

	require.Contains(t, page(controller.ServeHome), "needs the song relations")
	require.NoError(t, controller.songRelations.Start())
	exec(`INSERT INTO albums (id, right_path) VALUES (1, 'album')`)
	exec(`INSERT INTO tracks (id, album_id, filename) VALUES (1, 1, 'a'), (2, 1, 'b')`)
	exec(`INSERT INTO artists (id, name, music_brainz_id) VALUES (1, 'Max <Richter>', 'richter'), (2, 'Singer', 'singer'), (3, 'No ID', '')`)
	exec(`INSERT INTO track_credits (track_id, artist_id, role) VALUES (1, 1, 'composer'), (2, 2, 'composer'), (2, 3, 'composer')`)
	exec(`INSERT INTO genres (id, name) VALUES (1, 'Modern Classical')`)
	exec(`INSERT INTO composers (id, mbid, name, sort_name, born, died, verdict) VALUES (7, 'richter', 'Max <Richter>', '', '1966-03-22', '', 'unsure')`)
	exec(`INSERT INTO composer_artists VALUES (7, 1)`)
	exec(`INSERT INTO song_works (track_id, mbid, name, cover) VALUES (1, 'sleep', 'Sleep', false), (2, 'song', 'Song', false)`)

	home := page(controller.ServeHome)
	require.Contains(t, home, page(controller.ServeClassical))
	require.Contains(t, home, "please decide about 1 composers")
	composers := page(controller.ServeComposers)
	require.Contains(t, composers, "hard to tell, please decide")
	require.Contains(t, composers, `Max &lt;Richter&gt; <span class="text-gray-500">1966&ndash; 1 songs</span>`)

	require.Empty(t, post(controller.ServeSetComposerDo, "id=7", url.Values{"classical": {"yes"}}).flashW)
	composers = page(controller.ServeComposers)
	require.NotContains(t, composers, "hard to tell")
	require.Contains(t, composers, "automatic: not classical")
	require.Contains(t, composers, `<option value="yes" selected>`)
	require.Empty(t, post(controller.ServeSetComposerDo, "id=7", url.Values{"classical": {"no"}}).flashW)
	require.Contains(t, page(controller.ServeComposers), `<option value="no" selected>`)

	// nothing about them looks classical
	require.NotEmpty(t, post(controller.ServeAddComposerDo, "", url.Values{"name": {"No ID"}}).flashW)
	require.NotContains(t, page(controller.ServeComposers), "Singer")
	require.Empty(t, post(controller.ServeAddComposerDo, "", url.Values{"name": {" singer "}}).flashW)
	require.Contains(t, page(controller.ServeComposers), "Singer")
	require.Contains(t, page(controller.ServeClassical), "1 classical composers")
}

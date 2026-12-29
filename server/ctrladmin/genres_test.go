package ctrladmin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/scanner"
	"go.senan.xyz/gonic/server/ctrladmin/adminui"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
)

func newGenresTestController(t *testing.T) *Controller {
	t.Helper()

	controller := newDescriptionsTestController(t)
	controller.scanner = scanner.New(nil, controller.dbc, nil, nil, "", false, nil)
	return controller
}

func getGenres(t *testing.T, controller *Controller, query url.Values) *Response {
	t.Helper()

	resp := controller.ServeEditGenres(httptest.NewRequest(http.MethodGet, "/admin/edit_genres?"+query.Encode(), nil))
	require.Empty(t, resp.err)
	return resp
}

func postGenres(controller *Controller, id specid.ID, form url.Values) *Response {
	req := httptest.NewRequest(http.MethodPost, "/admin/edit_genres_do?id="+id.String(), strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return controller.ServeEditGenresDo(req)
}

func TestEditGenres(t *testing.T) {
	t.Parallel()

	controller := newGenresTestController(t)
	query := url.Values{"artist": {"weezer"}, "album": {"pinkerton"}}
	get := func() (tagged []string, picked [][]string) {
		genres := getGenres(t, controller, query).data.Genres
		require.Equal(t, "Pinkerton", genres.Album)
		for _, picker := range genres.Pickers {
			var names []string
			for _, entry := range picker.Picked {
				names = append(names, entry.Name)
			}
			picked = append(picked, names)
		}
		return genres.Tagged, picked
	}

	id := getGenres(t, controller, query).data.Genres.Selected.ID
	require.NoError(t, controller.dbc.Exec(`INSERT INTO genres (id, name) VALUES (1000, 'from the tags')`).Error)
	require.NoError(t, controller.dbc.Exec(`INSERT INTO album_genres (album_id, genre_id) VALUES (?, 1000)`, id.Value).Error)
	tagged, picked := get()
	require.Equal(t, []string{"from the tags"}, tagged)
	require.Equal(t, [][]string{nil, nil}, picked)

	save := func(form url.Values) {
		t.Helper()
		resp := postGenres(controller, id, form)
		require.Empty(t, resp.err)
		require.Empty(t, resp.flashW)
		require.Equal(t, "/admin/edit_genres?id="+id.String(), resp.redirect)
	}
	save(url.Values{"genre": {"32803", "58", "58"}, "descriptor": {"62070", "38093"}})
	tagged, picked = get()
	require.Equal(t, []string{"from the tags"}, tagged)
	require.Equal(t, [][]string{{"Krautrock", "European Free Jazz"}, {"cold", "angular"}}, picked)

	// both are saved, or none
	resp := postGenres(controller, id, url.Values{"genre": {"58"}, "descriptor": {"58"}})
	require.NotEmpty(t, resp.flashW)
	_, after := get()
	require.Equal(t, picked, after)
	require.NotEmpty(t, postGenres(controller, id, url.Values{"genre": {"Krautrock"}}).err)

	save(nil)
	tagged, picked = get()
	require.Equal(t, []string{"from the tags"}, tagged)
	require.Equal(t, [][]string{nil, nil}, picked)
}

func TestFindForGenres(t *testing.T) {
	t.Parallel()

	controller := newGenresTestController(t)
	for _, query := range []url.Values{
		{"artist": {"Weezer"}}, // it's about albums only
		{"album": {"Pinkerton"}},
		{"artist": {"Weezer"}, "album": {"other"}},
		{"id": {"al-999"}},
	} {
		resp := getGenres(t, controller, query)
		require.NotEmpty(t, resp.flashW, query)
		require.Nil(t, resp.data.Genres.Selected, query)
	}
	require.Len(t, getGenres(t, controller, url.Values{"artist": {"Weezer"}, "album": {"Weezer"}}).data.Genres.Matches, 2)
}

func TestGenresPage(t *testing.T) {
	t.Parallel()

	controller := newGenresTestController(t)
	query := url.Values{"artist": {"Weezer"}, "album": {"Pinkerton"}}
	id := getGenres(t, controller, query).data.Genres.Selected.ID
	require.Empty(t, postGenres(controller, id, url.Values{"genre": {"32803"}, "descriptor": {"38093"}}).flashW)

	req := httptest.NewRequest(http.MethodGet, "/admin/edit_genres?"+query.Encode(), nil)
	req = req.WithContext(context.WithValue(req.Context(), CtxUser, &db.User{Name: "admin", IsAdmin: true}))
	rec := httptest.NewRecorder()
	respHandler(adminui.TemplatesFS, func(path string) string { return path })(controller.ServeEditGenres).ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	for _, want := range []string{
		`action="/admin/edit_genres_do?id=` + id.String() + `"`,
		`<input type="hidden" name="genre" value="32803">`,
		`<input type="hidden" name="descriptor" value="38093">`,
		`{"id":468,"name":"Free Jazz","parents":[`,
		`{"id":37944,"name":"atmosphere","parents":[]}`,
	} {
		require.Contains(t, body, want)
	}
}

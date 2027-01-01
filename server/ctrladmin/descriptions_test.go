package ctrladmin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sentriz/gormstore"
	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic"
	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/relations"
	"go.senan.xyz/gonic/scanner"
	"go.senan.xyz/gonic/server/ctrladmin/adminui"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
)

func newDescriptionsTestController(t *testing.T) *Controller {
	t.Helper()

	dbc := newMockDB(t)
	artists := map[string]*db.Artist{}
	for _, artist := range []*db.Artist{
		{Name: "Weezer"},
		{Name: "Björk", NameUDec: "Bjork"},
		{Name: "Aesop Rock"},
		{Name: "Blockhead"},
		{Name: "billy woods"},
		{Name: "Billy Woods"},
		{Name: "Кино", NameUDec: "Kino"},
	} {
		require.NoError(t, dbc.Create(artist).Error)
		artists[artist.Name] = artist
	}
	for _, a := range []struct {
		album   db.Album
		artists []string
	}{
		{db.Album{LeftPath: "Weezer/", RightPath: "1994", TagTitle: "Weezer", TagAlbumArtist: "Weezer"}, []string{"Weezer"}},
		{db.Album{LeftPath: "Weezer/", RightPath: "2016", TagTitle: "Weezer", TagAlbumArtist: "Weezer"}, []string{"Weezer"}},
		{db.Album{RightPath: "pinkerton", TagTitle: "Pinkerton", TagAlbumArtist: "Weezer"}, []string{"Weezer"}},
		{db.Album{RightPath: "garbology", TagTitle: "Garbology", TagAlbumArtist: "Aesop Rock × Blockhead"}, []string{"Aesop Rock", "Blockhead"}},
		{db.Album{RightPath: "duets", TagTitle: "Duets", TagAlbumArtist: "Björk & Bonnie “Prince” Billy"}, []string{"Björk"}},
		{db.Album{RightPath: "dont", TagTitle: "Don't", TagAlbumArtist: "billy woods"}, []string{"billy woods"}},
	} {
		require.NoError(t, dbc.Create(&a.album).Error)
		for _, name := range a.artists {
			require.NoError(t, dbc.Create(&db.AlbumCredit{AlbumID: a.album.ID, ArtistID: artists[name].ID, Role: db.RoleAlbumArtist}).Error)
		}
	}
	return &Controller{dbc: dbc}
}

func getDescription(t *testing.T, controller *Controller, query url.Values) *Response {
	t.Helper()

	resp := controller.ServeEditDescription(httptest.NewRequest(http.MethodGet, "/admin/edit_description?"+query.Encode(), nil))
	require.Empty(t, resp.err)
	return resp
}

func postDescription(t *testing.T, controller *Controller, id specid.ID, text string) {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/admin/edit_description_do?id="+id.String(), strings.NewReader(url.Values{"text": {text}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp := controller.ServeEditDescriptionDo(req)
	require.Empty(t, resp.err)
	require.Empty(t, resp.flashW)
	require.Equal(t, "/admin/edit_description?id="+id.String(), resp.redirect)
}

func TestFindDescription(t *testing.T) {
	t.Parallel()

	controller := newDescriptionsTestController(t)
	for _, tc := range []struct {
		name, artist, album string
		found               []string
	}{
		{name: "artist", artist: "Weezer", found: []string{"Weezer"}},
		{name: "artist in another case, with spaces", artist: " weezer ", found: []string{"Weezer"}},
		{name: "artist without accents", artist: "bjork", found: []string{"Björk"}},
		{name: "artist in upper case with accents", artist: "BJÖRK", found: []string{"Björk"}},
		{name: "artist in another script", artist: "Кино", found: []string{"Кино"}},
		{name: "artist in there twice", artist: "billy woods", found: []string{"billy woods", "Billy Woods"}},
		{name: "part of an artist", artist: "Weez"},
		{name: "no artist", artist: " "},
		{name: "only an album", album: "Pinkerton"},
		{name: "album", artist: "weezer", album: "pinkerton", found: []string{"Pinkerton"}},
		{name: "album in there twice", artist: "Weezer", album: "Weezer", found: []string{"Weezer", "Weezer"}},
		{name: "album by its whole credit", artist: "aesop rock × blockhead", album: "Garbology", found: []string{"Garbology"}},
		{name: "album by its whole credit without accents", artist: "bjork & bonnie \"prince\" billy", album: "Duets", found: []string{"Duets"}},
		{name: "album by its whole credit in upper case", artist: "BJÖRK & BONNIE “PRINCE” BILLY", album: "Duets", found: []string{"Duets"}},
		{name: "album by one of its artists without accents", artist: "bjork", album: "Duets", found: []string{"Duets"}},
		{name: "album by one of its artists", artist: "Blockhead", album: "Garbology", found: []string{"Garbology"}},
		{name: "album with a curly quote", artist: "billy woods", album: "Don’t", found: []string{"Don't"}},
		{name: "album by another artist", artist: "Björk", album: "Pinkerton"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			resp := getDescription(t, controller, url.Values{"artist": {tc.artist}, "album": {tc.album}})
			desc := resp.data.Description
			var found []string
			for _, match := range desc.Matches {
				found = append(found, match.Name)
			}
			if desc.Selected != nil {
				found = append(found, desc.Selected.Name)
			}
			require.Equal(t, tc.found, found)
			require.Equal(t, len(tc.found) == 1, desc.Selected != nil)
			require.Equal(t, len(tc.found) == 0, len(resp.flashW) > 0)
		})
	}
}

func TestEditDescription(t *testing.T) {
	t.Parallel()

	controller := newDescriptionsTestController(t)
	const text = "A <b>\"great\"</b> one & so on.\n\nSecond paragraph  ."

	for _, query := range []url.Values{
		{"artist": {"Weezer"}},
		{"artist": {"Weezer"}, "album": {"Pinkerton"}},
	} {
		desc := getDescription(t, controller, query).data.Description
		require.Empty(t, desc.Text)
		require.False(t, desc.Manual)

		// browsers send textareas with \r\n
		postDescription(t, controller, desc.Selected.ID, "\r\n"+strings.ReplaceAll(text, "\n", "\r\n")+"\r\n")
		desc = getDescription(t, controller, query).data.Description
		require.Equal(t, text, desc.Text)
		require.True(t, desc.Manual)

		postDescription(t, controller, desc.Selected.ID, " \r\n")
		desc = getDescription(t, controller, query).data.Description
		require.Empty(t, desc.Text)
		require.False(t, desc.Manual)
	}

	// one from last.fm is shown like clients get it
	desc := getDescription(t, controller, url.Values{"artist": {"Aesop Rock"}}).data.Description
	require.NoError(t, controller.dbc.Create(&db.ArtistInfo{
		ID: desc.Selected.ID.Value, MusicBrainzArea: "New York",
		LastFMBiography: `Rap &amp; more. <a href="https://www.last.fm/music/x">Read more on Last.fm</a>`,
	}).Error)
	desc = getDescription(t, controller, url.Values{"id": {desc.Selected.ID.String()}}).data.Description
	require.Equal(t, "From New York.\n\nRap & more.", desc.Text)
	require.False(t, desc.Manual)
	require.Equal(t, "Aesop Rock", desc.Artist)

	// gone since the page was opened
	resp := getDescription(t, controller, url.Values{"id": {"al-999"}})
	require.Nil(t, resp.data.Description.Selected)
	require.NotEmpty(t, resp.flashW)
}

func TestDescriptionPage(t *testing.T) {
	t.Parallel()

	controller := newDescriptionsTestController(t)
	admin := &db.User{Name: "admin", IsAdmin: true}
	page := func(query url.Values) string {
		req := httptest.NewRequest(http.MethodGet, "/admin/edit_description?"+query.Encode(), nil)
		req = req.WithContext(context.WithValue(req.Context(), CtxUser, admin))
		rec := httptest.NewRecorder()
		respHandler(adminui.TemplatesFS, func(path string) string { return path })(controller.ServeEditDescription).ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Body.String()
	}

	desc := getDescription(t, controller, url.Values{"artist": {"Weezer"}}).data.Description
	postDescription(t, controller, desc.Selected.ID, "one </textarea> two")
	body := page(url.Values{"artist": {"Weezer"}})
	require.Contains(t, body, `action="/admin/edit_description_do?id=`+desc.Selected.ID.String()+`"`)
	require.Contains(t, body, "one &lt;/textarea&gt; two</textarea>")
	require.Contains(t, body, `value="save"`)

	body = page(url.Values{"artist": {"Weezer"}, "album": {"Weezer"}})
	require.NotContains(t, body, "<textarea")
	require.Contains(t, body, "Weezer/1994")
	require.Contains(t, body, "Weezer/2016")

	require.NotContains(t, page(url.Values{"artist": {"nobody"}}), "<textarea")
}

func TestDescriptionsOnlyForAdmin(t *testing.T) {
	t.Parallel()

	dbc := newDescriptionsTestController(t).dbc
	admin := db.User{Name: "boss", Password: "pw", IsAdmin: true}
	user := db.User{Name: "listener", Password: "pw"}
	require.NoError(t, dbc.Create(&admin).Error)
	require.NoError(t, dbc.Create(&user).Error)

	sessDB := gormstore.New(dbc.DB, []byte("0123456789abcdef0123456789abcdef"))
	controller, err := New(dbc, db.NewUserCache(dbc, time.Minute), sessDB, scanner.New(nil, dbc, nil, nil, "", false, nil), nil, nil, relations.New(dbc, nil, nil), testClassical(dbc), func(path string) string { return path })
	require.NoError(t, err)

	request := func(user db.User, method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		session, err := sessDB.New(req, gonic.Name)
		require.NoError(t, err)
		session.Values["user"] = user.ID
		rec := httptest.NewRecorder()
		require.NoError(t, sessDB.Save(req, rec, session))
		for _, cookie := range rec.Result().Cookies() { //nolint:bodyclose // a recorder's body needs no closing
			req.AddCookie(cookie)
		}
		rec = httptest.NewRecorder()
		controller.ServeHTTP(rec, req)
		return rec
	}

	require.NotContains(t, request(user, http.MethodGet, "/home", "").Body.String(), "/admin/edit_description")
	require.Contains(t, request(admin, http.MethodGet, "/home", "").Body.String(), "/admin/edit_description")

	require.NotContains(t, request(user, http.MethodGet, "/home", "").Body.String(), "/admin/edit_genres")
	require.Contains(t, request(admin, http.MethodGet, "/home", "").Body.String(), "/admin/edit_genres")

	const save = "/edit_description_do?id=ar-1"
	for _, rec := range []*httptest.ResponseRecorder{
		request(user, http.MethodGet, "/edit_description?artist=Weezer", ""),
		request(user, http.MethodPost, save, "text=mine"),
		request(user, http.MethodGet, "/edit_genres?artist=Weezer&album=Pinkerton", ""),
		request(user, http.MethodPost, "/edit_genres_do?id=al-3", "genre=58"),
	} {
		require.Equal(t, http.StatusSeeOther, rec.Code)
		require.Equal(t, "/admin/login", rec.Header().Get("Location"))
	}
	require.True(t, dbc.First(&db.ArtistInfo{}).RecordNotFound())

	require.Contains(t, request(admin, http.MethodGet, "/edit_description?artist=Weezer", "").Body.String(), "<textarea")

	// a link that somebody else made must not run anything
	body := request(admin, http.MethodGet, "/edit_description?artist="+url.QueryEscape(`"><script>alert(1)</script>`), "").Body.String()
	require.NotContains(t, body, "<script>alert")
	require.Equal(t, 2, strings.Count(body, "&lt;script&gt;alert(1)")) // the search field, and the message that there is none

	// neither must a name that a user chose
	require.NoError(t, dbc.Model(&user).Update("name", "<script>alert(1)</script>").Error)
	body = request(admin, http.MethodGet, "/change_password?user="+url.QueryEscape(user.Name), "").Body.String()
	require.NotContains(t, body, "<script>alert")
	require.Contains(t, body, "&lt;script&gt;alert(1)")

	request(admin, http.MethodPost, save, "text=mine")
	var info db.ArtistInfo
	require.NoError(t, dbc.First(&info).Error)
	require.Equal(t, "mine", info.LastFMBiography)
}

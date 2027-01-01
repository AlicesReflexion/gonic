package ctrladmin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sentriz/gormstore"
	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic"
	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/deps"
	"go.senan.xyz/gonic/infocache/albuminfocache"
	"go.senan.xyz/gonic/infocache/artistinfocache"
	"go.senan.xyz/gonic/lastfm"
	"go.senan.xyz/gonic/lastfm/mockclient"
	"go.senan.xyz/gonic/relations"
	"go.senan.xyz/gonic/scanner"
	"go.senan.xyz/gonic/server/ctrladmin/adminui"
)

func TestUpdateLastFMLanguage(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, previous, submitted, language string
		refresh                             bool
	}{
		{name: "set language", submitted: "de", language: "de", refresh: true},
		{name: "change language", previous: "de", submitted: "fr", language: "fr", refresh: true},
		{name: "restore default", previous: "de", refresh: true},
		{name: "keep language", previous: "de", submitted: " DE ", language: "de"},
		{name: "keep default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dbc := newMockDB(t)
			require.NoError(t, dbc.SetSetting(db.LastFMLanguage, tc.previous))

			artist := db.Artist{Name: "artist"}
			album := db.Album{RightPath: "album", TagAlbumArtist: "artist", TagTitle: "album"}
			require.NoError(t, dbc.Create(&artist).Error)
			require.NoError(t, dbc.Create(&album).Error)
			require.NoError(t, dbc.Create(&db.ArtistInfo{ID: artist.ID, LastFMBiography: "cached biography"}).Error)
			require.NoError(t, dbc.Create(&db.AlbumInfo{ID: album.ID, LastFMNotes: "cached notes"}).Error)

			controller := &Controller{dbc: dbc}
			form := url.Values{"api_key": {"key"}, "secret": {"secret"}, "lang": {tc.submitted}}
			req := httptest.NewRequest(http.MethodPost, "/admin/update_lastfm_api_key_do", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			resp := controller.ServeUpdateLastFMAPIKeyDo(req)
			require.Empty(t, resp.flashW)
			require.Equal(t, "/admin/home", resp.redirect)

			get := httptest.NewRequest(http.MethodGet, "/admin/update_lastfm_api_key", nil)
			get = get.WithContext(context.WithValue(get.Context(), CtxUser, &db.User{Name: "admin"}))
			page := httptest.NewRecorder()
			render := respHandler(adminui.TemplatesFS, func(path string) string { return path })
			render(controller.ServeUpdateLastFMAPIKey).ServeHTTP(page, get)
			require.Equal(t, http.StatusOK, page.Code)
			require.Contains(t, page.Body.String(), fmt.Sprintf(`id="lang" name="lang" value="%s"`, tc.language))

			var lookups atomic.Int32
			client := lastfm.NewClientCustom("agent", mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
				params := r.URL.Query()
				switch params.Get("method") {
				case "artist.getInfo":
					lookups.Add(1)
					require.Equal(t, tc.language, params.Get("lang"))
					require.Equal(t, tc.language != "", params.Has("lang"))
					fmt.Fprint(w, `<lfm><artist><bio><summary>new biography</summary></bio></artist></lfm>`)
				case "album.getInfo":
					lookups.Add(1)
					require.Equal(t, tc.language, params.Get("lang"))
					require.Equal(t, tc.language != "", params.Has("lang"))
					fmt.Fprint(w, `<lfm><album><wiki><content>new notes</content></wiki></album></lfm>`)
				default:
					fmt.Fprint(w, `<lfm></lfm>`)
				}
			}), func() (string, string, string, error) {
				language, err := dbc.GetSetting(db.LastFMLanguage)
				return "key", "secret", language, err
			})
			artistCache := artistinfocache.New(dbc, client, nil)
			albumCache := albuminfocache.New(dbc, client, nil)
			artistInfo, err := artistCache.GetOrLookup(context.Background(), artist.ID)
			require.NoError(t, err)
			albumInfo, err := albumCache.GetOrLookup(context.Background(), album.ID)
			require.NoError(t, err)
			if !tc.refresh {
				require.Equal(t, int32(0), lookups.Load())
				require.Equal(t, "cached biography", artistInfo.LastFMBiography)
				require.Equal(t, "cached notes", albumInfo.LastFMNotes)
				return
			}
			updatedArtist, err := artistCache.GetOrLookup(context.Background(), artist.ID)
			require.NoError(t, err)
			updatedAlbum, err := albumCache.GetOrLookup(context.Background(), album.ID)
			require.NoError(t, err)
			require.Equal(t, int32(2), lookups.Load())
			require.Equal(t, "new biography", updatedArtist.LastFMBiography)
			require.Equal(t, "new notes", updatedAlbum.LastFMNotes)
		})
	}
}

func newMockDB(t *testing.T) *db.DB {
	t.Helper()

	dbc, err := db.NewMock(deps.DBDriverOptions())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbc.Close()) })
	require.NoError(t, dbc.Migrate(db.MigrationContext{}))
	return dbc
}

func newAlbumFilesTestController(t *testing.T) *Controller {
	t.Helper()

	dbc := newMockDB(t)
	return &Controller{dbc: dbc, scanner: scanner.New(nil, dbc, nil, nil, "", false, nil), songRelations: relations.New(dbc, nil, nil), classical: testClassical(dbc)}
}

func renderAlbumFilesHome(t *testing.T, controller *Controller, user *db.User) string {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/admin/home", nil)
	req = req.WithContext(context.WithValue(req.Context(), CtxUser, user))
	rec := httptest.NewRecorder()
	render := respHandler(adminui.TemplatesFS, func(path string) string { return path })
	render(controller.ServeHome).ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	return rec.Body.String()
}

func postAlbumFiles(t *testing.T, controller *Controller, form url.Values) *Response {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/admin/update_album_files_do", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return controller.ServeUpdateAlbumFilesDo(req)
}

const albumFilesFormAction = `action="/admin/update_album_files_do"`

var inputTagExpr = regexp.MustCompile(`<input\b[^>]*>`)

// albumFilesCheckbox finds the album files checkbox in the rendered page
// regardless of attribute order or whitespace, and reports whether it is checked
func albumFilesCheckbox(t *testing.T, body string) (checked bool) {
	t.Helper()

	hasAttr := func(tag, attr string) bool {
		return regexp.MustCompile(`\s` + regexp.QuoteMeta(attr) + `(\s|>|/)`).MatchString(tag)
	}
	var found []string
	for _, tag := range inputTagExpr.FindAllString(body, -1) {
		if hasAttr(tag, `type="checkbox"`) && hasAttr(tag, `name="disabled"`) {
			found = append(found, tag)
		}
	}
	require.Len(t, found, 1, "expected exactly one album files checkbox")
	return hasAttr(found[0], "checked")
}

func TestAlbumFilesToggleDefault(t *testing.T) {
	t.Parallel()

	controller := newAlbumFilesTestController(t)
	admin := &db.User{ID: 1, Name: "admin", IsAdmin: true}

	body := renderAlbumFilesHome(t, controller, admin)
	require.Contains(t, body, albumFilesFormAction)
	require.Contains(t, body, "disable album supplementary file downloads")
	require.False(t, albumFilesCheckbox(t, body))
}

func TestAlbumFilesToggleDisable(t *testing.T) {
	t.Parallel()

	controller := newAlbumFilesTestController(t)
	admin := &db.User{ID: 1, Name: "admin", IsAdmin: true}

	resp := postAlbumFiles(t, controller, url.Values{"disabled": {"1"}})
	require.Empty(t, resp.flashW)
	require.Equal(t, "/admin/home", resp.redirect)
	require.Equal(t, []string{"album supplementary file downloads disabled"}, resp.flashN)

	val, err := controller.dbc.GetSetting(db.AlbumFilesDisabled)
	require.NoError(t, err)
	require.Equal(t, "true", val)

	body := renderAlbumFilesHome(t, controller, admin)
	require.True(t, albumFilesCheckbox(t, body))
}

func TestAlbumFilesToggleEnable(t *testing.T) {
	t.Parallel()

	controller := newAlbumFilesTestController(t)
	admin := &db.User{ID: 1, Name: "admin", IsAdmin: true}
	require.NoError(t, controller.dbc.SetSetting(db.AlbumFilesDisabled, "true"))

	resp := postAlbumFiles(t, controller, url.Values{})
	require.Empty(t, resp.flashW)
	require.Equal(t, "/admin/home", resp.redirect)
	require.Equal(t, []string{"album supplementary file downloads enabled"}, resp.flashN)

	val, err := controller.dbc.GetSetting(db.AlbumFilesDisabled)
	require.NoError(t, err)
	require.Equal(t, "false", val)

	body := renderAlbumFilesHome(t, controller, admin)
	require.False(t, albumFilesCheckbox(t, body))
}

func TestAlbumFilesToggleMalformedForm(t *testing.T) {
	t.Parallel()

	controller := newAlbumFilesTestController(t)
	require.NoError(t, controller.dbc.SetSetting(db.AlbumFilesDisabled, "true"))

	req := httptest.NewRequest(http.MethodPost, "/admin/update_album_files_do", strings.NewReader("disabled=%ZZ"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp := controller.ServeUpdateAlbumFilesDo(req)
	require.Equal(t, http.StatusBadRequest, resp.code)
	require.Empty(t, resp.redirect)

	// a malformed body must not be read as an unchecked box and re-enable downloads
	val, err := controller.dbc.GetSetting(db.AlbumFilesDisabled)
	require.NoError(t, err)
	require.Equal(t, "true", val)
}

func TestAlbumFilesToggleNonAdmin(t *testing.T) {
	t.Parallel()

	dbc := newMockDB(t)

	admin := db.User{Name: "boss", Password: "pw", IsAdmin: true}
	user := db.User{Name: "listener", Password: "pw"}
	require.NoError(t, dbc.Create(&admin).Error)
	require.NoError(t, dbc.Create(&user).Error)

	sessDB := gormstore.New(dbc.DB, []byte("0123456789abcdef0123456789abcdef"))
	scannr := scanner.New(nil, dbc, nil, nil, "", false, nil)
	resolve := func(path string) string { return path }
	controller, err := New(dbc, db.NewUserCache(dbc, time.Minute), sessDB, scannr, nil, nil, relations.New(dbc, nil, nil), testClassical(dbc), resolve)
	require.NoError(t, err)

	// the home page doesn't show the album files block to non admins
	body := renderAlbumFilesHome(t, controller, &user)
	require.NotContains(t, body, albumFilesFormAction)
	require.NotContains(t, body, "disable album supplementary file downloads")

	sessionCookies := func(userID int) []*http.Cookie {
		req := httptest.NewRequest(http.MethodGet, "/admin/home", nil)
		session, err := sessDB.New(req, gonic.Name)
		require.NoError(t, err)
		session.Values["user"] = userID
		rec := httptest.NewRecorder()
		require.NoError(t, sessDB.Save(req, rec, session))
		res := rec.Result()
		defer res.Body.Close()
		cookies := res.Cookies()
		require.NotEmpty(t, cookies)
		return cookies
	}
	post := func(cookies []*http.Cookie) *httptest.ResponseRecorder {
		form := url.Values{"disabled": {"1"}}
		// routes are mounted on the controller's sub-mux, which is served under /admin by the parent mux
		req := httptest.NewRequest(http.MethodPost, "/update_album_files_do", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		controller.ServeHTTP(rec, req)
		return rec
	}

	// a non admin is redirected by the admin chain and the setting is untouched
	rec := post(sessionCookies(user.ID))
	require.Equal(t, http.StatusSeeOther, rec.Code)
	require.Equal(t, "/admin/login", rec.Header().Get("Location"))
	val, err := dbc.GetSetting(db.AlbumFilesDisabled)
	require.NoError(t, err)
	require.Empty(t, val)

	// sanity check the same request goes through for an admin
	rec = post(sessionCookies(admin.ID))
	require.Equal(t, http.StatusSeeOther, rec.Code)
	require.Equal(t, "/admin/home", rec.Header().Get("Location"))
	val, err = dbc.GetSetting(db.AlbumFilesDisabled)
	require.NoError(t, err)
	require.Equal(t, "true", val)
}

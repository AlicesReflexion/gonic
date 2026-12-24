package ctrlsubsonic

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/mockfs"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
)

func TestAnimatedCoverArtXML(t *testing.T) {
	t.Parallel()
	a := &spec.AlbumRow{Album: db.Album{
		ID: 7, AnimatedCover: "cover.mp4", AnimatedCoverVersion: "123",
		AnimatedCoverWidth: 900, AnimatedCoverHeight: 1200,
	}}
	album := spec.NewAlbumByTags(a, nil)
	data, err := xml.Marshal(album)
	require.NoError(t, err)
	require.Contains(t, string(data), `<animatedCoverArt id="al-7-anim-123" aspectRatio="3:4" contentType="video/mp4" width="900" height="1200">`)
}

func TestAnimatedCoverArt(t *testing.T) {
	t.Parallel()
	m := mockfs.New(t)
	m.SetTrack("artist/album/song.flac", func(*mockfs.TagInfo) {})
	m.AddCover("artist/album/cover.jpg")
	m.ScanAndClean()
	var album db.Album
	require.NoError(t, m.DB().Where("right_path=?", "album").First(&album).Error)
	user := &db.User{Name: "listener", Password: "pw"}
	require.NoError(t, m.DB().Create(user).Error)
	c, err := New(m.DB(), db.NewUserCache(m.DB(), time.Minute), nil, false,
		[]MusicPath{{Path: m.TmpDir()}}, "", "", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, func(in string) string { return in })
	require.NoError(t, err)
	serve := func(endpoint, id string, headers http.Header) *httptest.ResponseRecorder {
		q := url.Values{"u": {user.Name}, "p": {user.Password}, "c": {mockClientName}, "f": {"json"}}
		if id != "" {
			q.Set("id", id)
		}
		req := httptest.NewRequest(http.MethodGet, endpoint+"?"+q.Encode(), nil)
		for name, values := range headers {
			req.Header[name] = values
		}
		rr := httptest.NewRecorder()
		c.ServeHTTP(rr, req)
		return rr
	}
	albumID := album.SID().String()
	var extensions albumFilesJSON
	require.NoError(t, json.Unmarshal(serve("/getOpenSubsonicExtensions", "", nil).Body.Bytes(), &extensions))
	require.Contains(t, extensions.Resp.OpenSubsonicExtensions, spec.OpenSubsonicExtension{Name: "animatedCoverArt", Versions: []int{1}})
	require.NotContains(t, serve("/getAlbum", albumID, nil).Body.String(), "animatedCoverArt")

	const video = "original mp4 bytes"
	path := filepath.Join(m.TmpDir(), "artist", "album", "cover.mp4")
	require.NoError(t, os.WriteFile(path, []byte(video), 0o600))
	m.ScanAndClean()
	var result struct {
		Response struct {
			Album struct {
				Cover    string                  `json:"coverArt"`
				Animated []spec.AnimatedCoverArt `json:"animatedCoverArt"`
				Songs    []struct {
					Animated []spec.AnimatedCoverArt `json:"animatedCoverArt"`
				} `json:"song"`
			} `json:"album"`
		} `json:"subsonic-response"`
	}
	require.NoError(t, json.Unmarshal(serve("/getAlbum", albumID, nil).Body.Bytes(), &result))
	got := result.Response.Album
	require.Equal(t, albumID, got.Cover)
	require.Len(t, got.Animated, 1)
	require.Len(t, got.Songs, 1)
	require.Equal(t, got.Animated, got.Songs[0].Animated)
	id := got.Animated[0].ID
	require.NotEmpty(t, id)
	require.Equal(t, spec.AnimatedCoverArt{ID: id, ContentType: "video/mp4", AspectRatio: "1:1"}, got.Animated[0])
	require.Contains(t, serve("/getMusicDirectory", albumID, nil).Body.String(), id)

	const endpoint = "/getAnimatedCoverArt"
	rr := serve(endpoint, id, nil)
	require.Equal(t, http.StatusOK, rr.Code)
	require.Equal(t, video, rr.Body.String())
	require.Equal(t, "video/mp4", rr.Header().Get("Content-Type"))
	require.Equal(t, "private, max-age=1209600, immutable", rr.Header().Get("Cache-Control"))
	require.Equal(t, "bytes", rr.Header().Get("Accept-Ranges"))
	require.NotEmpty(t, rr.Header().Get("ETag"))
	require.Equal(t, http.StatusNotModified, serve(endpoint, id, http.Header{"If-None-Match": {rr.Header().Get("ETag")}}).Code)
	rr = serve(endpoint, id, http.Header{"Range": {"bytes=2-6"}})
	require.Equal(t, http.StatusPartialContent, rr.Code)
	require.Equal(t, video[2:7], rr.Body.String())
	require.Equal(t, "bytes 2-6/18", rr.Header().Get("Content-Range"))

	requireSubsonicError(t, serve(endpoint, "", nil).Body.String(), 10)
	for _, bad := range []string{albumID, id + "x", "../cover.mp4", "tr-1-anim-any", "al-9999-anim-any"} {
		requireSubsonicError(t, serve(endpoint, bad, nil).Body.String(), 70)
	}
	unauth := httptest.NewRecorder()
	c.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, endpoint+"?u=listener&p=wrong&c=test&f=json&id="+id, nil))
	requireSubsonicError(t, unauth.Body.String(), 40)

	require.NoError(t, os.WriteFile(path, []byte("new video"), 0o600))
	requireSubsonicError(t, serve(endpoint, id, nil).Body.String(), 70)
	m.ScanAndClean()
	require.NoError(t, json.Unmarshal(serve("/getAlbum", albumID, nil).Body.Bytes(), &result))
	newID := result.Response.Album.Animated[0].ID
	require.NotEqual(t, id, newID)
	require.Equal(t, "new video", serve(endpoint, newID, nil).Body.String())
	require.NoError(t, os.Remove(path))
	requireSubsonicError(t, serve(endpoint, newID, nil).Body.String(), 70)
}

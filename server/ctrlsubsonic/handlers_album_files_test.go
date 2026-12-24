package ctrlsubsonic

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.senan.xyz/wrtag/tags/normtag"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/mockfs"
	"go.senan.xyz/gonic/scanner"
	"go.senan.xyz/gonic/server/ctrlsubsonic/params"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
	"go.senan.xyz/gonic/tags"
)

type albumFilesFixture struct {
	contr    *Controller
	dbc      *db.DB
	musicDir string // the configured music directory
	dir      string // the album directory
	album    db.Album
	admin    *db.User
	nonAdmin *db.User
}

// newAlbumFilesFixture scans an album at artist/album with two tracks, a cover,
// and a bonus/ child album, then lays the supplementary files out on disk
func newAlbumFilesFixture(t *testing.T, excludePattern string, files ...string) *albumFilesFixture {
	t.Helper()
	return newAlbumFilesFixtureTracks(t, excludePattern, nil, files...)
}

// newAlbumFilesFixtureTracks is newAlbumFilesFixture with extra tracks, relative to the album directory
func newAlbumFilesFixtureTracks(t *testing.T, excludePattern string, extraTracks []string, files ...string) *albumFilesFixture {
	t.Helper()

	m := mockfs.NewWithExcludePattern(t, excludePattern)
	setTrack := func(p string) {
		m.SetTrack(p, func(info *mockfs.TagInfo) {
			normtag.Set(info.Tags, normtag.Artist, "artist")
			normtag.Set(info.Tags, normtag.AlbumArtist, "artist")
			normtag.Set(info.Tags, normtag.Album, filepath.Base(filepath.Dir(p)))
			normtag.Set(info.Tags, normtag.Title, filepath.Base(p))
		})
	}
	setTrack("artist/album/01 - One.flac")
	setTrack("artist/album/02 - Two.flac")
	setTrack("artist/album/bonus/01 - Bonus.flac")
	for _, p := range extraTracks {
		setTrack("artist/album/" + p)
	}
	m.AddCover("artist/album/cover.jpg")
	m.ScanAndClean()

	f := &albumFilesFixture{
		dbc:      m.DB(),
		musicDir: m.TmpDir(),
		dir:      filepath.Join(m.TmpDir(), "artist", "album"),
		admin:    &db.User{ID: 1, Name: "admin", Password: "admin", IsAdmin: true},
		nonAdmin: &db.User{ID: 2, Name: "user", Password: "user"},
	}
	require.NoError(t, f.dbc.Where("right_path=?", "album").First(&f.album).Error)
	require.Equal(t, "cover.jpg", f.album.Cover)

	for _, p := range files {
		f.write(t, p, p)
	}

	f.contr = &Controller{
		dbc:          f.dbc,
		scanner:      scanner.New(nil, f.dbc, nil, nil, excludePattern, false, nil),
		musicPaths:   []MusicPath{{Path: f.musicDir}},
		albumFileKey: DeriveAlbumFileKey([]byte("test-key")),
	}
	return f
}

func (f *albumFilesFixture) write(t *testing.T, relPath, content string) {
	t.Helper()
	abs := filepath.Join(f.dir, filepath.FromSlash(relPath))
	require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
	require.NoError(t, os.WriteFile(abs, []byte(content), 0o600))
}

func albumFilesRequest(user *db.User, urlPath string, q url.Values) (*httptest.ResponseRecorder, *http.Request) {
	q.Set("u", user.Name)
	q.Set("p", user.Password)
	q.Set("v", "1")
	q.Set("c", mockClientName)
	req := httptest.NewRequest(http.MethodGet, urlPath+"?"+q.Encode(), nil)
	ctx := req.Context()
	ctx = context.WithValue(ctx, CtxParams, params.New(req))
	ctx = context.WithValue(ctx, CtxUser, user)
	return httptest.NewRecorder(), req.WithContext(ctx)
}

type albumFilesJSON struct {
	Resp struct {
		Status string `json:"status"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		AlbumFiles *struct {
			File []spec.AlbumFile `json:"file"`
		} `json:"albumFiles"`
		OpenSubsonicExtensions []spec.OpenSubsonicExtension `json:"openSubsonicExtensions"`
	} `json:"subsonic-response"`
}

func (f *albumFilesFixture) getRaw(t *testing.T, user *db.User, id string) string {
	t.Helper()
	q := url.Values{"f": {"json"}}
	if id != "" {
		q.Set("id", id)
	}
	rr, req := albumFilesRequest(user, "/getAlbumFiles", q)
	resp(f.contr.ServeGetAlbumFiles).ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	return rr.Body.String()
}

func (f *albumFilesFixture) get(t *testing.T, user *db.User, id string) albumFilesJSON {
	t.Helper()
	var out albumFilesJSON
	require.NoError(t, json.Unmarshal([]byte(f.getRaw(t, user, id)), &out))
	return out
}

func (f *albumFilesFixture) list(t *testing.T) []spec.AlbumFile {
	t.Helper()
	out := f.get(t, f.admin, f.album.SID().String())
	require.Nil(t, out.Resp.Error)
	require.NotNil(t, out.Resp.AlbumFiles)
	return out.Resp.AlbumFiles.File
}

func (f *albumFilesFixture) names(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, file := range f.list(t) {
		names = append(names, file.Name)
	}
	return names
}

func (f *albumFilesFixture) token(t *testing.T, name string) string {
	t.Helper()
	for _, file := range f.list(t) {
		if file.Name == name {
			return file.Token
		}
	}
	t.Fatalf("no file %q listed", name)
	return ""
}

func (f *albumFilesFixture) download(t *testing.T, user *db.User, token string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	q := url.Values{"f": {"json"}}
	if token != "" {
		q.Set("token", token)
	}
	rr, req := albumFilesRequest(user, "/downloadAlbumFile", q)
	for k, vs := range header {
		req.Header[k] = vs
	}
	respRaw(f.contr.ServeDownloadAlbumFile).ServeHTTP(rr, req)
	return rr
}

func requireSubsonicError(t *testing.T, body string, code int) {
	t.Helper()
	var out albumFilesJSON
	require.NoError(t, json.Unmarshal([]byte(body), &out), body)
	require.Equal(t, "failed", out.Resp.Status)
	require.NotNil(t, out.Resp.Error)
	require.Equal(t, code, out.Resp.Error.Code, out.Resp.Error.Message)
}

func trySymlink(t *testing.T, oldname, newname string) {
	t.Helper()
	if err := os.Symlink(oldname, newname); err != nil {
		t.Skipf("can't create symlinks here: %v", err)
	}
}

func TestAlbumFilesListJSON(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf", "scans/01.jpg", "info.txt", "rip.cue")

	files := f.list(t)
	require.Len(t, files, 4)
	byName := map[string]spec.AlbumFile{}
	for _, file := range files {
		require.NotEmpty(t, file.Token)
		byName[file.Name] = file
	}
	require.Equal(t, "application/pdf", byName["booklet.pdf"].ContentType)
	require.Equal(t, int64(len("booklet.pdf")), byName["booklet.pdf"].Size)
	require.Equal(t, "image/jpeg", byName["scans/01.jpg"].ContentType)
	require.Equal(t, "text/plain", byName["info.txt"].ContentType)
	require.Equal(t, "text/plain", byName["rip.cue"].ContentType)

	// only the documented fields are exposed
	raw := f.getRaw(t, f.admin, f.album.SID().String())
	var generic struct {
		Resp struct {
			AlbumFiles struct {
				File []map[string]any `json:"file"`
			} `json:"albumFiles"`
		} `json:"subsonic-response"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &generic))
	require.Len(t, generic.Resp.AlbumFiles.File, 4)
	for _, file := range generic.Resp.AlbumFiles.File {
		require.Len(t, file, 4)
		for _, k := range []string{"token", "name", "contentType", "size"} {
			require.Contains(t, file, k)
		}
	}
}

func TestAlbumFilesListXML(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf")

	rr, req := albumFilesRequest(f.admin, "/getAlbumFiles", url.Values{"id": {f.album.SID().String()}})
	resp(f.contr.ServeGetAlbumFiles).ServeHTTP(rr, req)
	require.Equal(t, "application/xml", rr.Header().Get("Content-Type"))

	var out struct {
		XMLName    xml.Name `xml:"subsonic-response"`
		Status     string   `xml:"status,attr"`
		AlbumFiles struct {
			Files []spec.AlbumFile `xml:"file"`
		} `xml:"albumFiles"`
	}
	require.NoError(t, xml.Unmarshal(rr.Body.Bytes(), &out), rr.Body.String())
	require.Equal(t, "ok", out.Status)
	require.Len(t, out.AlbumFiles.Files, 1)
	require.Equal(t, "booklet.pdf", out.AlbumFiles.Files[0].Name)
	require.Equal(t, "application/pdf", out.AlbumFiles.Files[0].ContentType)
	require.Equal(t, int64(len("booklet.pdf")), out.AlbumFiles.Files[0].Size)
	require.NotEmpty(t, out.AlbumFiles.Files[0].Token)
}

func TestAlbumFilesEmptyList(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "")

	raw := f.getRaw(t, f.admin, f.album.SID().String())
	require.Contains(t, raw, `"albumFiles":{"file":[]}`)
}

func TestAlbumFilesBadIDs(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf")

	var track db.Track
	require.NoError(t, f.dbc.Where("album_id=?", f.album.ID).First(&track).Error)
	var artistFolder db.Album
	require.NoError(t, f.dbc.Where("id=?", f.album.ParentID).First(&artistFolder).Error)

	tcs := []struct {
		name string
		id   string
		code int
	}{
		{"missing", "", 10},
		{"garbage", "nope", 70},
		{"bad prefix", "xx-1", 70},
		{"track id", track.SID().String(), 70},
		{"artist id", (&specid.ID{Type: specid.Artist, Value: 1}).String(), 70},
		{"unknown album", (&specid.ID{Type: specid.Album, Value: 99999}).String(), 70},
		{"folder without tracks", artistFolder.SID().String(), 70},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requireSubsonicError(t, f.getRaw(t, f.admin, tc.id), tc.code)
		})
	}
}

func TestAlbumFilesOrderingAndCap(t *testing.T) {
	t.Parallel()
	var files []string
	for i := range 30 {
		files = append(files, fmt.Sprintf("scans/%02d.jpg", i))
	}
	for i := range 30 {
		files = append(files, fmt.Sprintf("z-root-%02d.png", i))
	}
	files = append(files, "a-first.pdf")
	f := newAlbumFilesFixture(t, "", files...)

	names := f.names(t)
	require.Len(t, names, maxAlbumFiles)
	// breadth first: every root file comes before any file in a subdirectory
	require.Equal(t, "a-first.pdf", names[0])
	require.Equal(t, "z-root-00.png", names[1])
	require.Equal(t, "z-root-29.png", names[30])
	require.Equal(t, "scans/00.jpg", names[31])
	require.Equal(t, "scans/18.jpg", names[49])
}

func TestAlbumFilesDepth(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "",
		"root.pdf",
		"a/one.pdf",
		"a/b/two.pdf",
		"a/b/c/three.pdf",
		"a/b/c/d/four.pdf",
	)
	require.Equal(t, []string{"root.pdf", "a/one.pdf", "a/b/two.pdf", "a/b/c/three.pdf"}, f.names(t))

	// too deep paths are refused at download, even if correctly signed
	key, err := f.contr.getAlbumFileKey()
	require.NoError(t, err)
	rr := f.download(t, f.admin, encodeAlbumFileToken(key, f.album.ID, "a/b/c/d/four.pdf"), nil)
	requireSubsonicError(t, rr.Body.String(), 70)
}

func TestAlbumFilesDenylist(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "",
		// kept
		"info.txt",
		"lineage.TXT",
		"booklet.pdf",
		"scans/cover.jpg",    // cover name, but not in the album dir
		"scans/01 - One.txt", // track stem, but not in the album dir
		"Artwork/Folder.jpg", // not the album cover
		"rip.log",
		// lyrics
		"01 - One.lrc",
		"02 - Two.LRC",
		"scans/other.lrc",
		"01 - one.TXT", // track stem, case insensitive
		"02 - Two.txt",
		// audio by extension
		"hidden-track.mp3",
		"bonus.OPUS",
		"x.dsf",
		"x.wv",
		"x.m4a",
		"scans/x.ogg",
		"x.mod",
		// hidden and system
		".DS_Store",
		"._booklet.pdf",
		".gonicignore-not-really",
		"Thumbs.db",
		"ehthumbs.db",
		"Desktop.ini",
		".hidden/inside.pdf",
		"@eaDir/inside.pdf",
		"@EADIR/inside2.pdf",
	)
	require.Equal(t, []string{
		"booklet.pdf",
		"info.txt",
		"lineage.TXT",
		"rip.log",
		"Artwork/Folder.jpg",
		"scans/01 - One.txt",
		"scans/cover.jpg",
	}, f.names(t))
}

func TestAlbumFilesExcludeAnimatedCovers(t *testing.T) {
	t.Parallel()
	files := []string{"cover.mp4", "art/cover.mp4", "extra/Cover.MP4"}
	f := newAlbumFilesFixture(t, "", files...)
	require.Empty(t, f.names(t))
	for _, name := range files {
		token := encodeAlbumFileToken(f.contr.albumFileKey, f.album.ID, name)
		requireSubsonicError(t, f.download(t, f.admin, token, nil).Body.String(), 70)
	}
}

func TestAlbumFilesTagReaderAudio(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf", "weird.xyzaudio")
	f.contr.tagReader = extTagReader{ext: ".xyzaudio"}
	require.Equal(t, []string{"booklet.pdf"}, f.names(t))
}

type extTagReader struct {
	ext string
}

func (r extTagReader) CanRead(absPath string) bool { return filepath.Ext(absPath) == r.ext }
func (r extTagReader) Read(string) (tags.Properties, map[string][]string, error) {
	return tags.Properties{}, nil, nil
}
func (r extTagReader) ReadCover(string) ([]byte, error) { return nil, nil }

func TestAlbumFilesChildAlbum(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf", "bonus/notes.pdf")
	require.Equal(t, []string{"booklet.pdf"}, f.names(t))

	key, err := f.contr.getAlbumFileKey()
	require.NoError(t, err)
	rr := f.download(t, f.admin, encodeAlbumFileToken(key, f.album.ID, "bonus/notes.pdf"), nil)
	requireSubsonicError(t, rr.Body.String(), 70)
}

func TestAlbumFilesIgnoreMarker(t *testing.T) {
	t.Parallel()

	t.Run("subdirectory", func(t *testing.T) {
		t.Parallel()
		f := newAlbumFilesFixture(t, "", "booklet.pdf", "private/secret.pdf", "private/deep/secret.pdf")
		tok := f.token(t, "private/secret.pdf")
		f.write(t, "private/"+scanner.IgnoreMarker, "")
		require.Equal(t, []string{"booklet.pdf"}, f.names(t))
		requireSubsonicError(t, f.download(t, f.admin, tok, nil).Body.String(), 70)
	})

	t.Run("album directory", func(t *testing.T) {
		t.Parallel()
		f := newAlbumFilesFixture(t, "", "booklet.pdf")
		tok := f.token(t, "booklet.pdf")
		f.write(t, scanner.IgnoreMarker, "")
		raw := f.getRaw(t, f.admin, f.album.SID().String())
		require.Contains(t, raw, `"albumFiles":{"file":[]}`)
		requireSubsonicError(t, f.download(t, f.admin, tok, nil).Body.String(), 70)
	})
}

func TestAlbumFilesExcludePattern(t *testing.T) {
	t.Parallel()

	t.Run("files and directories", func(t *testing.T) {
		t.Parallel()
		f := newAlbumFilesFixture(t, `(\.nfo$|[/\\]private$)`, "booklet.pdf", "release.nfo", "private/secret.pdf", "scans/x.nfo")
		require.Equal(t, []string{"booklet.pdf"}, f.names(t))

		key, err := f.contr.getAlbumFileKey()
		require.NoError(t, err)
		for _, p := range []string{"release.nfo", "private/secret.pdf", "scans/x.nfo"} {
			rr := f.download(t, f.admin, encodeAlbumFileToken(key, f.album.ID, p), nil)
			requireSubsonicError(t, rr.Body.String(), 70)
		}
	})

	t.Run("newly excluded", func(t *testing.T) {
		t.Parallel()
		f := newAlbumFilesFixture(t, "", "booklet.pdf")
		tok := f.token(t, "booklet.pdf")
		f.contr.scanner = scanner.New(nil, f.dbc, nil, nil, `booklet\.pdf$`, false, nil)
		require.Empty(t, f.names(t))
		requireSubsonicError(t, f.download(t, f.admin, tok, nil).Body.String(), 70)
	})

	t.Run("album directory", func(t *testing.T) {
		t.Parallel()
		f := newAlbumFilesFixture(t, "", "booklet.pdf")
		tok := f.token(t, "booklet.pdf")
		f.contr.scanner = scanner.New(nil, f.dbc, nil, nil, `[/\\]album$`, false, nil)
		require.Empty(t, f.names(t))
		requireSubsonicError(t, f.download(t, f.admin, tok, nil).Body.String(), 70)
	})
}

func TestAlbumFilesSymlinks(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf", "scans/01.jpg")

	outside := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.MkdirAll(outside, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.pdf"), []byte("secret"), 0o600))

	trySymlink(t, filepath.Join(outside, "secret.pdf"), filepath.Join(f.dir, "link.pdf"))
	trySymlink(t, outside, filepath.Join(f.dir, "linkdir"))
	trySymlink(t, filepath.Join(f.dir, "booklet.pdf"), filepath.Join(f.dir, "scans", "inner.pdf"))

	require.Equal(t, []string{"booklet.pdf", "scans/01.jpg"}, f.names(t))

	key, err := f.contr.getAlbumFileKey()
	require.NoError(t, err)
	for _, p := range []string{"link.pdf", "linkdir/secret.pdf", "scans/inner.pdf"} {
		rr := f.download(t, f.admin, encodeAlbumFileToken(key, f.album.ID, p), nil)
		requireSubsonicError(t, rr.Body.String(), 70)
	}

	// a listed file swapped for a symlink after listing is refused too
	tok := f.token(t, "scans/01.jpg")
	require.NoError(t, os.Remove(filepath.Join(f.dir, "scans", "01.jpg")))
	trySymlink(t, filepath.Join(outside, "secret.pdf"), filepath.Join(f.dir, "scans", "01.jpg"))
	requireSubsonicError(t, f.download(t, f.admin, tok, nil).Body.String(), 70)
}

func TestAlbumFilesSymlinkedMusicRoot(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf")

	// the album dir itself being reached via a symlink is fine
	link := filepath.Join(t.TempDir(), "linked-root")
	trySymlink(t, filepath.Dir(filepath.Dir(f.dir)), link)
	require.NoError(t, f.dbc.Model(&db.Album{}).Where("id=?", f.album.ID).Update("root_dir", link).Error)
	f.contr.musicPaths = []MusicPath{{Path: link}}

	tok := f.token(t, "booklet.pdf")
	rr := f.download(t, f.admin, tok, nil)
	require.Equal(t, http.StatusOK, rr.Code)
	require.Equal(t, "booklet.pdf", rr.Body.String())
}

func TestAlbumFilesDownload(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf")
	f.write(t, "scans/Ünïcödé Ωμέγα #1;x.png", "0123456789")
	f.write(t, "page.html", "<script>alert(1)</script>")
	f.write(t, "logo.svg", `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)

	t.Run("headers", func(t *testing.T) {
		t.Parallel()
		rr := f.download(t, f.nonAdmin, f.token(t, "scans/Ünïcödé Ωμέγα #1;x.png"), nil)
		require.Equal(t, http.StatusOK, rr.Code)
		require.Equal(t, "0123456789", rr.Body.String())
		require.Equal(t, "image/png", rr.Header().Get("Content-Type"))
		require.Equal(t, "nosniff", rr.Header().Get("X-Content-Type-Options"))
		require.Equal(t, "default-src 'none'; sandbox", rr.Header().Get("Content-Security-Policy"))
		require.Equal(t, "10", rr.Header().Get("Content-Length"))

		disp, dispParams, err := mime.ParseMediaType(rr.Header().Get("Content-Disposition"))
		require.NoError(t, err)
		require.Equal(t, "attachment", disp)
		require.Equal(t, "Ünïcödé Ωμέγα #1;x.png", dispParams["filename"]) // basename only
		require.NotContains(t, rr.Header().Get("Content-Disposition"), "scans")
	})

	t.Run("html and svg are sandboxed attachments", func(t *testing.T) {
		t.Parallel()
		for name, contentType := range map[string]string{"page.html": "text/html", "logo.svg": "image/svg+xml"} {
			rr := f.download(t, f.nonAdmin, f.token(t, name), nil)
			require.Equal(t, http.StatusOK, rr.Code)
			require.Equal(t, contentType, rr.Header().Get("Content-Type"))
			require.True(t, strings.HasPrefix(rr.Header().Get("Content-Disposition"), "attachment"))
			require.Equal(t, "nosniff", rr.Header().Get("X-Content-Type-Options"))
			require.Equal(t, "default-src 'none'; sandbox", rr.Header().Get("Content-Security-Policy"))
		}
	})

	t.Run("range", func(t *testing.T) {
		t.Parallel()
		rr := f.download(t, f.admin, f.token(t, "scans/Ünïcödé Ωμέγα #1;x.png"), http.Header{"Range": {"bytes=2-5"}})
		require.Equal(t, http.StatusPartialContent, rr.Code)
		require.Equal(t, "2345", rr.Body.String())
		require.Equal(t, "bytes 2-5/10", rr.Header().Get("Content-Range"))
	})

	t.Run("missing token", func(t *testing.T) {
		t.Parallel()
		requireSubsonicError(t, f.download(t, f.admin, "", nil).Body.String(), 10)
	})

	t.Run("tampered token", func(t *testing.T) {
		t.Parallel()
		tok := f.token(t, "booklet.pdf")
		for _, bad := range []string{
			"nope",
			tok[:len(tok)-2],
			flipMiddleChar(tok),
			"x" + tok,
		} {
			requireSubsonicError(t, f.download(t, f.admin, bad, nil).Body.String(), 70)
		}
		// signed with another key
		other := encodeAlbumFileToken(DeriveAlbumFileKey([]byte("other")), f.album.ID, "booklet.pdf")
		requireSubsonicError(t, f.download(t, f.admin, other, nil).Body.String(), 70)
	})

	t.Run("bad paths", func(t *testing.T) {
		t.Parallel()
		key, err := f.contr.getAlbumFileKey()
		require.NoError(t, err)
		for _, p := range []string{"", "../album/booklet.pdf", "/booklet.pdf", "scans/../booklet.pdf", "./booklet.pdf", "scans//x.png", `scans\x.png`, "booklet.pdf\x00", "scans/", "01 - One.flac", "cover.jpg"} {
			rr := f.download(t, f.admin, encodeAlbumFileToken(key, f.album.ID, p), nil)
			requireSubsonicError(t, rr.Body.String(), 70)
		}
		// valid path, wrong album
		rr := f.download(t, f.admin, encodeAlbumFileToken(key, f.album.ParentID, "booklet.pdf"), nil)
		requireSubsonicError(t, rr.Body.String(), 70)
	})
}

// flipMiddleChar changes a character in the middle of s, so it never lands on unused trailing base64 bits
func flipMiddleChar(s string) string {
	i := len(s) / 2
	c := byte('A')
	if s[i] == 'A' {
		c = 'B'
	}
	return s[:i] + string(c) + s[i+1:]
}

func TestAlbumFilesStale(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf", "scans/01.jpg")
	bookletTok := f.token(t, "booklet.pdf")
	scanTok := f.token(t, "scans/01.jpg")

	require.NoError(t, os.Remove(filepath.Join(f.dir, "booklet.pdf")))
	requireSubsonicError(t, f.download(t, f.admin, bookletTok, nil).Body.String(), 70)

	// replaced by a directory
	require.NoError(t, os.RemoveAll(filepath.Join(f.dir, "scans")))
	require.NoError(t, os.MkdirAll(filepath.Join(f.dir, "scans", "01.jpg"), 0o755))
	requireSubsonicError(t, f.download(t, f.admin, scanTok, nil).Body.String(), 70)

	// album removed from the db
	require.NoError(t, f.dbc.Where("album_id=?", f.album.ID).Delete(&db.Track{}).Error)
	f.write(t, "booklet.pdf", "back")
	requireSubsonicError(t, f.download(t, f.admin, bookletTok, nil).Body.String(), 70)
}

func TestAlbumFilesTokenKey(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf")

	key := DeriveAlbumFileKey([]byte("sess"))
	require.Equal(t, key, DeriveAlbumFileKey([]byte("sess")))
	require.NotEqual(t, []byte("sess"), key)
	require.NotEqual(t, key, DeriveAlbumFileKey([]byte("other")))

	albumID, relPath, ok := decodeAlbumFileToken(key, encodeAlbumFileToken(key, 42, "a/b.pdf"))
	require.True(t, ok)
	require.Equal(t, 42, albumID)
	require.Equal(t, "a/b.pdf", relPath)

	// a controller without a key refuses to serve, and never writes to the db
	tok := f.token(t, "booklet.pdf")
	before, err := f.dbc.GetSetting(db.SessionKey)
	require.NoError(t, err)
	f.contr.albumFileKey = nil
	requireSubsonicError(t, f.getRaw(t, f.admin, f.album.SID().String()), 0)
	requireSubsonicError(t, f.download(t, f.admin, tok, nil).Body.String(), 0)
	after, err := f.dbc.GetSetting(db.SessionKey)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAlbumFilesDisabled(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf")
	tok := f.token(t, "booklet.pdf")

	extensions := func() []string {
		rr, req := albumFilesRequest(f.admin, "/getOpenSubsonicExtensions", url.Values{"f": {"json"}})
		resp(f.contr.ServeGetOpenSubsonicExtensions).ServeHTTP(rr, req)
		var out albumFilesJSON
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
		var names []string
		for _, ext := range out.Resp.OpenSubsonicExtensions {
			names = append(names, ext.Name)
		}
		return names
	}

	require.Contains(t, extensions(), "albumFiles")
	require.NoError(t, f.dbc.SetSetting(db.AlbumFilesDisabled, "false"))
	require.Contains(t, extensions(), "albumFiles")

	require.NoError(t, f.dbc.SetSetting(db.AlbumFilesDisabled, "true"))
	require.NotContains(t, extensions(), "albumFiles")
	require.Contains(t, extensions(), "transcoding")
	requireSubsonicError(t, f.getRaw(t, f.admin, f.album.SID().String()), 50)
	requireSubsonicError(t, f.download(t, f.admin, tok, nil).Body.String(), 50)

	// regular track downloads are unaffected
	var track db.Track
	require.NoError(t, f.dbc.Where("album_id=?", f.album.ID).Order("filename").First(&track).Error)
	rr, req := albumFilesRequest(f.nonAdmin, "/download", url.Values{"f": {"json"}, "id": {track.SID().String()}})
	respRaw(f.contr.ServeStream).ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	require.NotContains(t, rr.Header().Get("Content-Type"), "json")

	require.NoError(t, f.dbc.SetSetting(db.AlbumFilesDisabled, ""))
	require.Contains(t, extensions(), "albumFiles")
	rr = f.download(t, f.admin, tok, nil)
	require.Equal(t, http.StatusOK, rr.Code)
}

func TestAlbumFilesNonAdmin(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf")

	out := f.get(t, f.nonAdmin, f.album.SID().String())
	require.Nil(t, out.Resp.Error)
	require.Len(t, out.Resp.AlbumFiles.File, 1)
	rr := f.download(t, f.nonAdmin, out.Resp.AlbumFiles.File[0].Token, nil)
	require.Equal(t, http.StatusOK, rr.Code)
	require.Equal(t, "booklet.pdf", rr.Body.String())
}

func TestAlbumFilesContentType(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"a.PDF":     "application/pdf",
		"a.jpeg":    "image/jpeg",
		"a.tiff":    "image/tiff",
		"a.svg":     "image/svg+xml",
		"a.accurip": "text/plain",
		"a.md":      "text/markdown",
		"a.m3u8":    "audio/x-mpegurl",
		"a.pls":     "audio/x-scpls",
		"a.epub":    "application/epub+zip",
		"a.unknown": "application/octet-stream",
		"noext":     "application/octet-stream",
	} {
		require.Equal(t, want, albumFileContentType(name), name)
	}
}

func TestAlbumFilesAncestors(t *testing.T) {
	t.Parallel()

	requireBlocked := func(t *testing.T, f *albumFilesFixture, tok string) {
		t.Helper()
		raw := f.getRaw(t, f.admin, f.album.SID().String())
		require.Contains(t, raw, `"albumFiles":{"file":[]}`)
		requireSubsonicError(t, f.download(t, f.admin, tok, nil).Body.String(), 70)
	}

	t.Run("ignore marker in artist directory", func(t *testing.T) {
		t.Parallel()
		f := newAlbumFilesFixture(t, "", "booklet.pdf")
		tok := f.token(t, "booklet.pdf")
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(f.dir), scanner.IgnoreMarker), nil, 0o600))
		requireBlocked(t, f, tok)
	})

	t.Run("ignore marker in music directory", func(t *testing.T) {
		t.Parallel()
		f := newAlbumFilesFixture(t, "", "booklet.pdf")
		tok := f.token(t, "booklet.pdf")
		require.NoError(t, os.WriteFile(filepath.Join(f.album.RootDir, scanner.IgnoreMarker), nil, 0o600))
		requireBlocked(t, f, tok)
	})

	t.Run("exclude pattern on artist directory", func(t *testing.T) {
		t.Parallel()
		f := newAlbumFilesFixture(t, "", "booklet.pdf")
		tok := f.token(t, "booklet.pdf")
		f.contr.scanner = scanner.New(nil, f.dbc, nil, nil, `[/\\]artist$`, false, nil)
		requireBlocked(t, f, tok)
	})
}

func TestAlbumFilesSymlinkedAncestors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		dir  func(f *albumFilesFixture) string
	}{
		{"album directory", func(f *albumFilesFixture) string { return f.dir }},
		{"artist directory", func(f *albumFilesFixture) string { return filepath.Dir(f.dir) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newAlbumFilesFixture(t, "", "booklet.pdf")
			tok := f.token(t, "booklet.pdf")

			// move the real directory away and put a symlink to it in its place
			dir := tc.dir(f)
			moved := filepath.Join(t.TempDir(), "moved")
			require.NoError(t, os.Rename(dir, moved))
			if err := os.Symlink(moved, dir); err != nil {
				require.NoError(t, os.Rename(moved, dir))
				t.Skipf("can't create symlinks here: %v", err)
			}

			raw := f.getRaw(t, f.admin, f.album.SID().String())
			require.Contains(t, raw, `"albumFiles":{"file":[]}`)
			requireSubsonicError(t, f.download(t, f.admin, tok, nil).Body.String(), 70)
		})
	}
}

func TestAlbumFilesNestedChildAlbum(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixtureTracks(t, "", []string{"Extras/BonusDisc/bonus.flac"},
		"booklet.pdf",
		"Extras/notes.pdf",
		"Extras/BonusDisc/bonus.txt",
		"Extras/BonusDisc/cover.jpg",
	)
	require.Equal(t, []string{"booklet.pdf", "Extras/notes.pdf"}, f.names(t))

	key, err := f.contr.getAlbumFileKey()
	require.NoError(t, err)
	for _, p := range []string{"Extras/BonusDisc/bonus.txt", "Extras/BonusDisc/cover.jpg"} {
		rr := f.download(t, f.admin, encodeAlbumFileToken(key, f.album.ID, p), nil)
		requireSubsonicError(t, rr.Body.String(), 70)
	}
	rr := f.download(t, f.admin, f.token(t, "Extras/notes.pdf"), nil)
	require.Equal(t, http.StatusOK, rr.Code)
}

func TestAlbumFilesDirCap(t *testing.T) {
	t.Parallel()
	files := []string{"booklet.pdf"}
	for i := range maxAlbumFileDirs + 20 {
		files = append(files, fmt.Sprintf("d%03d/.keep", i))
	}
	files = append(files, fmt.Sprintf("d%03d/late.pdf", maxAlbumFileDirs+19))
	f := newAlbumFilesFixture(t, "", files...)
	require.Equal(t, []string{"booklet.pdf"}, f.names(t))
}

func TestAlbumFilesUnservableNames(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("backslashes are path separators on windows")
	}
	f := newAlbumFilesFixture(t, "", "booklet.pdf")
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, `back\slash.pdf`), nil, 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(f.dir, `back\dir`), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, `back\dir`, "x.pdf"), nil, 0o600))
	require.Equal(t, []string{"booklet.pdf"}, f.names(t))
}

func TestAlbumFilesRemovedMusicPath(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf")
	tok := f.token(t, "booklet.pdf")

	// an unclean but equivalent configured path still matches
	f.contr.musicPaths = []MusicPath{{Path: f.musicDir + string(filepath.Separator)}}
	require.Equal(t, []string{"booklet.pdf"}, f.names(t))

	// the music directory is dropped from the config, but its rows stay in the db until a rescan
	f.contr.musicPaths = []MusicPath{{Path: t.TempDir()}}
	requireSubsonicError(t, f.getRaw(t, f.admin, f.album.SID().String()), 70)
	requireSubsonicError(t, f.download(t, f.admin, tok, nil).Body.String(), 70)

	f.contr.musicPaths = nil
	requireSubsonicError(t, f.getRaw(t, f.admin, f.album.SID().String()), 70)
	requireSubsonicError(t, f.download(t, f.admin, tok, nil).Body.String(), 70)

	// restoring it serves the same token again
	f.contr.musicPaths = []MusicPath{{Path: f.musicDir}}
	rr := f.download(t, f.admin, tok, nil)
	require.Equal(t, http.StatusOK, rr.Code)
	require.Equal(t, "booklet.pdf", rr.Body.String())
}

func TestAlbumFilesRoutes(t *testing.T) {
	t.Parallel()
	f := newAlbumFilesFixture(t, "", "booklet.pdf")

	user := &db.User{Name: "routes", Password: "routes-pw"}
	require.NoError(t, f.dbc.Create(user).Error)

	contr, err := New(
		f.dbc, db.NewUserCache(f.dbc, time.Minute), f.contr.scanner, false,
		[]MusicPath{{Path: f.musicDir}}, "", "", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		DeriveAlbumFileKey([]byte("routes-key")), func(in string) string { return in },
	)
	require.NoError(t, err)

	serve := func(urlPath string, q url.Values) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, urlPath+"?"+q.Encode(), nil)
		rr := httptest.NewRecorder()
		contr.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		return rr
	}
	authed := func(extra url.Values) url.Values {
		q := url.Values{"u": {user.Name}, "p": {user.Password}, "v": {"1"}, "c": {mockClientName}, "f": {"json"}}
		for k, vs := range extra {
			q[k] = vs
		}
		return q
	}
	decode := func(rr *httptest.ResponseRecorder) albumFilesJSON {
		t.Helper()
		var out albumFilesJSON
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out), rr.Body.String())
		return out
	}

	// extensions
	out := decode(serve("/getOpenSubsonicExtensions", authed(nil)))
	require.Nil(t, out.Resp.Error)
	var names []string
	for _, ext := range out.Resp.OpenSubsonicExtensions {
		names = append(names, ext.Name)
	}
	require.Contains(t, names, "albumFiles")

	// auth middleware
	for _, q := range []url.Values{
		authed(url.Values{"p": {"wrong"}, "id": {f.album.SID().String()}}),
		authed(url.Values{"u": {"nobody"}, "id": {f.album.SID().String()}}),
	} {
		requireSubsonicError(t, serve("/getAlbumFiles", q).Body.String(), 40)
		requireSubsonicError(t, serve("/downloadAlbumFile", q).Body.String(), 40)
	}
	missing := authed(nil)
	missing.Del("c")
	requireSubsonicError(t, serve("/getAlbumFiles", missing).Body.String(), 10)

	// listing
	out = decode(serve("/getAlbumFiles", authed(url.Values{"id": {f.album.SID().String()}})))
	require.Nil(t, out.Resp.Error)
	require.NotNil(t, out.Resp.AlbumFiles)
	require.Len(t, out.Resp.AlbumFiles.File, 1)
	file := out.Resp.AlbumFiles.File[0]
	require.Equal(t, "booklet.pdf", file.Name)

	// raw download
	rr := serve("/downloadAlbumFile", authed(url.Values{"token": {file.Token}}))
	require.Equal(t, "booklet.pdf", rr.Body.String())
	require.Equal(t, "application/pdf", rr.Header().Get("Content-Type"))
	require.Equal(t, "nosniff", rr.Header().Get("X-Content-Type-Options"))
	require.Contains(t, rr.Header().Get("Content-Disposition"), "attachment")

	// tokens are signed with this controller's key, not the fixture's
	requireSubsonicError(t, serve("/downloadAlbumFile", authed(url.Values{"token": {f.token(t, "booklet.pdf")}})).Body.String(), 70)
}

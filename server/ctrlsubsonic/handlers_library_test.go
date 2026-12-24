package ctrlsubsonic

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
	"go.senan.xyz/gonic/library"
)

func TestGetLibrary(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	get := func(h handlerSubsonicRaw, gzipped bool, query url.Values) (rr *httptest.ResponseRecorder, body map[string]any) {
		t.Helper()
		rr, req := makeHTTPMock(query, f.admin)
		if gzipped {
			req.Header.Set("Accept-Encoding", "gzip, deflate")
		}
		respRaw(h).ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		require.Equal(t, "application/json", rr.Header().Get("Content-Type"))
		var r io.Reader = rr.Body
		if rr.Header().Get("Content-Encoding") == "gzip" {
			var err error
			r, err = gzip.NewReader(r)
			require.NoError(t, err)
		}
		require.NoError(t, json.NewDecoder(r).Decode(&body))
		return rr, body
	}

	rr, file := get(f.contr.ServeGetLibrary, true, url.Values{})
	require.Equal(t, "gzip", rr.Header().Get("Content-Encoding"))
	require.Equal(t, "no-store", rr.Header().Get("Cache-Control"))
	require.InDelta(t, library.Version, file["version"], 0)
	require.Equal(t, []any{"m-0", "m-1"}, file["musicFolders"])

	rr, plain := get(f.contr.ServeGetLibrary, false, url.Values{})
	require.Empty(t, rr.Header().Get("Content-Encoding"))
	require.Equal(t, file, plain)

	since := url.Values{"since": {file["revision"].(string)}}
	_, changes := get(f.contr.ServeGetLibraryChanges, true, since)
	require.Equal(t, map[string]any{
		"type": "changes", "revision": file["revision"], "more": false, "tables": map[string]any{}, "removed": map[string]any{},
	}, changes)

	require.NoError(t, f.dbc.Exec(`UPDATE tracks SET tag_title='title'`).Error)
	rr, changes = get(f.contr.ServeGetLibraryChanges, true, since)
	require.Equal(t, "gzip", rr.Header().Get("Content-Encoding"))
	require.NotEqual(t, file["revision"], changes["revision"])
	require.Contains(t, changes["tables"], "songs")

	_, reset := get(f.contr.ServeGetLibraryChanges, true, url.Values{"since": {"unknown"}})
	require.Equal(t, map[string]any{"type": "reset"}, reset)
	_, failed := get(f.contr.ServeGetLibraryChanges, true, url.Values{})
	require.Contains(t, failed, "subsonic-response")
}

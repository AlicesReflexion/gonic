package ctrlsubsonic

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/lastfm"
)

func TestPieces(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	shim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mbid := r.URL.Query().Get("mbid"); mbid != "sonata" {
			_, _ = io.WriteString(w, `<lfm status="ok"><description status="failed" retryafter="60"/></lfm>`)
			return
		}
		_, _ = io.WriteString(w, `<lfm status="ok"><description status="ok"><text>A sonata</text><url>https://example.com</url>
			<work><name>Sonata</name></work></description></lfm>`)
	}))
	defer shim.Close()
	f.contr.lastFMClient = lastfm.NewClient("", func() (string, string, string, error) { return "key", "", "", nil })
	f.contr.lastFMClient.BaseURL = shim.URL

	for _, stmt := range []string{
		`INSERT INTO composers (id, mbid, name, sort_name, born, died, verdict, classical) VALUES (1, 'c', 'Composer', '', '', '', 'yes', true)`,
		`INSERT INTO works (id, mbid, composer_id, kind, parent, position, variant, variant_of, listed, extra, name, note, english, part, numeral,
				set_name, key, nickname, tempo, opus, catalogue, numbers, form, type, scoring, status, arrangers, cocomposers, sources, piece_id)
			SELECT id, mbid, 1, kind, parent, 1, '', '', true, false, mbid, '', '', '', '', '', '', '', '', '', '', '[]', '', '', '[]', '[]', '[]', '[]', '{}', 1
			FROM (SELECT 1 id, 'sonata' mbid, 'piece' kind, '' parent UNION SELECT 2, 'largo', 'movement', 'sonata')`,
	} {
		require.NoError(t, f.dbc.Exec(stmt).Error)
	}

	get := func(h handlerSubsonicRaw, query url.Values) (body map[string]any) {
		t.Helper()
		rr, req := makeHTTPMock(query, f.admin)
		respRaw(h).ServeHTTP(rr, req)
		require.Equal(t, "application/json", rr.Header().Get("Content-Type"))
		require.NoError(t, json.NewDecoder(rr.Body).Decode(&body))
		return body
	}
	movements := get(f.contr.ServeGetPieceMovements, url.Values{"id": {"wo-1"}})["tables"].(map[string]any)["movements"].(map[string]any)
	require.Equal(t, []any{"wo-2"}, movements["id"])
	require.Equal(t, []any{"largo"}, movements["title"])
	require.Equal(t, map[string]any{"status": "ok", "text": "A sonata", "url": "https://example.com", "about": "Sonata"},
		get(f.contr.ServeGetPieceDescription, url.Values{"id": {"wo-1"}}))
	require.Equal(t, map[string]any{"status": "failed", "retryAfter": 60.},
		get(f.contr.ServeGetPieceDescription, url.Values{"id": {"wo-2"}}))
	for _, query := range []url.Values{{"id": {"wo-3"}}, {"id": {"tr-1"}}, {}} {
		require.Contains(t, get(f.contr.ServeGetPieceMovements, query), "subsonic-response")
	}
}

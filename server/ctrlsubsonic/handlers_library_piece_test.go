package ctrlsubsonic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"go.senan.xyz/gonic/lastfm"
)

func TestPieces(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	var asked int
	status := "ok"
	wait := make(chan struct{})
	close(wait)
	shim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		<-wait
		if mbid := r.URL.Query().Get("mbid"); mbid != "sonata" || status != "ok" {
			_, _ = io.WriteString(w, `<lfm status="ok"><description status="failed" retryafter="60"/></lfm>`)
			return
		}
		_, _ = io.WriteString(w, `<lfm status="ok"><description status="ok"><text>A sonata</text><url>https://example.com</url>
			<work><name>Sonata</name></work></description></lfm>`)
	}))
	defer shim.Close()
	f.contr.lastFMClient = lastfm.NewClient("", func() (string, string, string, error) { return "key", "", "", nil })
	f.contr.lastFMClient.BaseURL = shim.URL
	f.contr.lastFMClient.Limiter = rate.NewLimiter(0, 0) // these don't wait for what runs in the background

	for _, stmt := range []string{
		`INSERT INTO composers (id, mbid, name, sort_name, born, died, verdict, classical) VALUES (1, 'c', 'Composer', '', '', '', 'yes', true)`,
		`INSERT INTO works (id, mbid, composer_id, kind, parent, position, variant, variant_of, listed, extra, name, note, english, part, numeral,
				set_name, key, nickname, tempo, opus, catalogue, numbers, form, type, scoring, status, arrangers, cocomposers, sources, piece_id)
			SELECT id, mbid, 1, kind, parent, 1, '', '', true, false, mbid, '', '', '', '', '', '', '', '', '', '', '[]', '', '', '[]', '[]', '[]', '[]', '{}', 1
			FROM (SELECT 1 id, 'sonata' mbid, 'piece' kind, '' parent UNION SELECT 2, 'largo', 'movement', 'sonata' UNION SELECT 3, 'presto', 'movement', 'sonata')`,
		`INSERT INTO incipits VALUES (1, 'ok', 'pae', '@clef:C-1' || char(10) || '@data:4C', 'vl 1', true, 'RISM', 'https://example.com', 'CC BY 3.0'),
			(2, 'none', '', '', '', false, '', '', '')`,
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
	require.Equal(t, []any{"wo-2", "wo-3"}, movements["id"])
	require.Equal(t, []any{"largo", "presto"}, movements["title"])

	// descriptions are stored, but not failures
	sonata := map[string]any{"status": "ok", "text": "A sonata", "url": "https://example.com", "about": "Sonata"}
	for range 2 {
		require.Equal(t, sonata, get(f.contr.ServeGetPieceDescription, url.Values{"id": {"wo-1"}}))
	}
	require.Equal(t, 1, asked)
	for range 2 {
		require.Equal(t, map[string]any{"status": "failed", "retryAfter": 60.}, get(f.contr.ServeGetPieceDescription, url.Values{"id": {"wo-2"}}))
	}
	require.Equal(t, 3, asked)
	// old ones are looked up again, and are still there if that fails
	expire := func() {
		t.Helper()
		require.NoError(t, f.dbc.Exec(`UPDATE work_descriptions SET updated=updated-?, answer=replace(answer, 'A sonata', 'Old')`, keepPieceDescription.Milliseconds()).Error)
	}
	expire()
	status = "failed"
	require.Equal(t, "Old", get(f.contr.ServeGetPieceDescription, url.Values{"id": {"wo-1"}})["text"])
	require.Equal(t, 4, asked)
	status = "ok"
	for range 2 {
		require.Equal(t, sonata, get(f.contr.ServeGetPieceDescription, url.Values{"id": {"wo-1"}}))
	}
	require.Equal(t, 5, asked)
	// someone who leaves and comes back gets the same lookup
	expire()
	wait = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.contr.lookUpPieceDescription(ctx, "wo-1", "sonata")
	require.ErrorIs(t, err, context.Canceled)
	time.AfterFunc(50*time.Millisecond, func() { close(wait) })
	require.Equal(t, sonata, get(f.contr.ServeGetPieceDescription, url.Values{"id": {"wo-1"}}))
	require.Equal(t, 6, asked)

	require.Equal(t, map[string]any{"incipits": []any{
		map[string]any{"id": "wo-1", "status": "ok", "format": "pae", "notation": "@clef:C-1\n@data:4C", "voice": "vl 1", "isOther": true,
			"source": "RISM", "url": "https://example.com", "license": "CC BY 3.0"},
		map[string]any{"id": "wo-2", "status": "none"},
		map[string]any{"id": "wo-3", "status": "unknown"},
	}}, get(f.contr.ServeGetPieceIncipits, url.Values{"id": {"wo-1"}}))
	for _, query := range []url.Values{{"id": {"wo-4"}}, {"id": {"tr-1"}}, {}} {
		require.Contains(t, get(f.contr.ServeGetPieceMovements, query), "subsonic-response")
		require.Contains(t, get(f.contr.ServeGetPieceIncipits, query), "subsonic-response")
		require.Contains(t, get(f.contr.ServeGetPieceDescription, query), "subsonic-response")
	}
}

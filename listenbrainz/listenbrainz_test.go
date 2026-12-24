package listenbrainz_test

import (
	"context"
	"crypto/tls"
	_ "embed"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/listenbrainz"
	"go.senan.xyz/gonic/scrobble"
)

func TestScrobble(t *testing.T) {
	t.Parallel()

	client := listenbrainz.NewClientCustom(
		"agent",
		newMockClient(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPost, r.Method)
			require.Equal(t, "/1/submit-listens", r.URL.Path)
			require.Equal(t, "application/json", r.Header.Get("Content-Type"))
			require.Equal(t, "Token token1", r.Header.Get("Authorization"))
			bodyBytes, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.JSONEq(t, submitListensRequest, string(bodyBytes))

			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"accepted": 1}`))
		}),
	)

	err := client.Scrobble(
		t.Context(),
		db.User{ListenBrainzURL: "https://listenbrainz.org", ListenBrainzToken: "token1"},
		scrobble.Track{
			Track:                "title",
			Artist:               "artist",
			Album:                "album",
			TrackNumber:          1,
			Duration:             242 * time.Second,
			MusicBrainzID:        "00000000-0000-0000-0000-000000000000",
			MusicBrainzReleaseID: "00000000-0000-0000-0000-000000000001",
		},
		time.Unix(1683804525, 0),
		true,
	)
	require.NoError(t, err)
}

func TestScrobbleUnauthorized(t *testing.T) {
	t.Parallel()

	client := listenbrainz.NewClientCustom(
		"agent",
		newMockClient(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPost, r.Method)
			require.Equal(t, "/1/submit-listens", r.URL.Path)
			require.Equal(t, "application/json", r.Header.Get("Content-Type"))
			require.Equal(t, "Token token1", r.Header.Get("Authorization"))

			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"code": 401, "error": "Invalid authorization token."}`))
		}),
	)

	err := client.Scrobble(
		t.Context(),
		db.User{ListenBrainzURL: "https://listenbrainz.org", ListenBrainzToken: "token1"},
		scrobble.Track{Track: "title", Artist: "artist", Album: "album", TrackNumber: 1},
		time.Now(),
		true,
	)

	require.ErrorIs(t, err, listenbrainz.ErrListenBrainz)
}

func TestScrobbleServerError(t *testing.T) {
	t.Parallel()

	client := listenbrainz.NewClientCustom(
		"agent",
		newMockClient(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPost, r.Method)
			require.Equal(t, "/1/submit-listens", r.URL.Path)
			require.Equal(t, "application/json", r.Header.Get("Content-Type"))
			require.Equal(t, "Token token1", r.Header.Get("Authorization"))

			w.WriteHeader(http.StatusInternalServerError)
		}),
	)

	err := client.Scrobble(
		t.Context(),
		db.User{ListenBrainzURL: "https://listenbrainz.org", ListenBrainzToken: "token1"},
		scrobble.Track{Track: "title", Artist: "artist", Album: "album", TrackNumber: 1},
		time.Now(),
		true,
	)

	require.ErrorIs(t, err, listenbrainz.ErrListenBrainz)
}

func TestScrobbleAnswers(t *testing.T) {
	t.Parallel()

	const page = "\n<!DOCTYPE html><title>Down for maintenance</title>"
	for _, tc := range []struct {
		status int
		body   string
		err    error // nil if the listen counts as sent
		not    error
	}{
		{http.StatusOK, `{"status": "ok"}`, nil, nil},
		{http.StatusOK, "", nil, nil},
		{http.StatusOK, page, scrobble.ErrLater, scrobble.ErrRejected},
		{http.StatusBadRequest, `{"code": 400, "error": "no artist"}`, scrobble.ErrRejected, scrobble.ErrLater},
		{http.StatusBadRequest, page, listenbrainz.ErrListenBrainz, scrobble.ErrRejected},
		{http.StatusBadRequest, "", listenbrainz.ErrListenBrainz, scrobble.ErrRejected},
		{http.StatusBadGateway, page, listenbrainz.ErrListenBrainz, scrobble.ErrRejected},
	} {
		client := listenbrainz.NewClientCustom("agent", newMockClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			w.Write([]byte(tc.body))
		}))
		err := client.Scrobble(t.Context(), db.User{ListenBrainzURL: "https://listenbrainz.org", ListenBrainzToken: "token1"},
			scrobble.Track{Track: "title", Artist: "artist"}, time.Now(), true)
		if tc.err == nil {
			require.NoError(t, err)
			continue
		}
		require.ErrorIs(t, err, tc.err)
		require.NotErrorIs(t, err, tc.not)
	}
}

func TestScrobbleAnswerCutShort(t *testing.T) {
	t.Parallel()
	client := listenbrainz.NewClientCustom("agent", newMockClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.Write([]byte(`{"status"`))
	}))
	require.NoError(t, client.Scrobble(t.Context(), db.User{ListenBrainzURL: "https://listenbrainz.org", ListenBrainzToken: "token1"},
		scrobble.Track{Track: "title", Artist: "artist"}, time.Now(), true))
}

func newMockClient(tb testing.TB, handler http.HandlerFunc) *http.Client {
	tb.Helper()

	server := httptest.NewTLSServer(handler)
	tb.Cleanup(server.Close)

	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return net.Dial(network, server.Listener.Addr().String())
			},
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, //nolint:gosec
			},
		},
	}
}

//go:embed testdata/submit_listens_request.json
var submitListensRequest string

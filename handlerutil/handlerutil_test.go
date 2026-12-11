package handlerutil

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRedactedURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"no query", "/rest/ping", "/rest/ping"},
		{"password", "/rest/ping?u=alice&p=secret&v=1.16", "/rest/ping?p=redacted&u=alice&v=1.16"},
		{"token and salt", "/rest/ping?u=alice&t=abc&s=xyz&v=1.16", "/rest/ping?s=redacted&t=redacted&u=alice&v=1.16"},
		{"API key", "/rest/ping?apiKey=secret&u=alice", "/rest/ping?apiKey=redacted&u=alice"},
		{"empty values", "/rest/ping?p=&t=&s=&apiKey=", "/rest/ping?apiKey=redacted&p=redacted&s=redacted&t=redacted"},
		{"repeated keys", "/rest/ping?p=first&p=second&u=alice&u=bob", "/rest/ping?p=redacted&u=alice&u=bob"},
		{"no value", "/rest/ping?u=alice&p", "/rest/ping?p=redacted&u=alice"},
		{"encoded key", "/rest/ping?%70=secret&u=alice", "/rest/ping?p=redacted&u=alice"},
		{"malformed value", "/rest/ping?p=%zz&u=alice", "/rest/ping?u=alice"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u, err := url.Parse(tt.in)
			require.NoError(t, err)
			original := *u
			require.Equal(t, tt.want, redactedURL(u).String())
			require.Equal(t, original, *u)
		})
	}
}

func TestBasicCORSExposesTotalCount(t *testing.T) {
	t.Parallel()

	for _, method := range []string{http.MethodGet, http.MethodOptions} {
		rr := httptest.NewRecorder()
		BasicCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).
			ServeHTTP(rr, httptest.NewRequest(method, "/rest/getAlbumList2", nil))
		require.Equal(t, "X-Total-Count", rr.Header().Get("Access-Control-Expose-Headers"), method)
	}
}

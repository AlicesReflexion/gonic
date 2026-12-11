package ctrlsubsonic

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAlbumListTotalCount(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	handlers := []struct {
		name string
		h    handlerSubsonic
		key  string
	}{
		{"getAlbumList2", f.contr.ServeGetAlbumListTwo, "albumList2"},
		{"getAlbumList", f.contr.ServeGetAlbumList, "albumList"},
	}

	cases := []struct {
		name   string
		params url.Values
		total  int
	}{
		{"alphabetical_by_name", url.Values{"type": {"alphabeticalByName"}}, 9},
		{"alphabetical_by_artist", url.Values{"type": {"alphabeticalByArtist"}}, 9},
		{"by_year", url.Values{"type": {"byYear"}, "fromYear": {"2018"}, "toYear": {"2021"}}, 4},
		{"by_genre", url.Values{"type": {"byGenre"}, "genre": {"Rock"}}, 5},
		{"frequent", url.Values{"type": {"frequent"}}, 2},
		{"recent", url.Values{"type": {"recent"}}, 2},
		{"starred", url.Values{"type": {"starred"}}, 2},
		{"highest", url.Values{"type": {"highest"}}, 1},
		{"newest", url.Values{"type": {"newest"}}, 9},
		{"random", url.Values{"type": {"random"}}, 9},
		{"music_folder_0", url.Values{"type": {"alphabeticalByName"}, "musicFolderId": {"0"}}, 7},
		{"music_folder_1", url.Values{"type": {"alphabeticalByName"}, "musicFolderId": {"1"}}, 2},
		{"music_folder_1_frequent", url.Values{"type": {"frequent"}, "musicFolderId": {"1"}}, 0},
	}

	get := func(t *testing.T, h handlerSubsonic, key string, params url.Values, extra url.Values) (string, int) {
		t.Helper()
		q := maps.Clone(params)
		maps.Copy(q, extra)
		rr, req := makeHTTPMock(q, f.admin)
		resp(h).ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)

		var body map[string]map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		var list struct {
			Album []json.RawMessage `json:"album"`
		}
		require.NoError(t, json.Unmarshal(body["subsonic-response"][key], &list))
		return rr.Header().Get("X-Total-Count"), len(list.Album)
	}

	for _, hc := range handlers {
		for _, tc := range cases {
			t.Run(hc.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				total := strconv.Itoa(tc.total)

				header, n := get(t, hc.h, hc.key, tc.params, url.Values{"size": {"500"}})
				require.Equal(t, total, header)
				require.Equal(t, tc.total, n)

				// the total ignores paging
				header, n = get(t, hc.h, hc.key, tc.params, url.Values{"size": {"1"}, "offset": {"1"}})
				require.Equal(t, total, header)
				require.Equal(t, min(1, max(0, tc.total-1)), n)

				// a page past the end is empty but still reports the total
				header, n = get(t, hc.h, hc.key, tc.params, url.Values{"size": {"10"}, "offset": {"100"}})
				require.Equal(t, total, header)
				require.Zero(t, n)

				// size 0 only counts
				header, n = get(t, hc.h, hc.key, tc.params, url.Values{"size": {"0"}})
				require.Equal(t, total, header)
				require.Zero(t, n)
			})
		}
	}
}

func TestAlbumListTotalCountUserScoped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	for _, tc := range []struct {
		listType string
		total    string
	}{
		{"starred", "1"},
		{"highest", "1"},
		{"frequent", "1"},
	} {
		rr, req := makeHTTPMock(url.Values{"type": {tc.listType}}, f.alt)
		resp(f.contr.ServeGetAlbumListTwo).ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		require.Equal(t, tc.total, rr.Header().Get("X-Total-Count"), tc.listType)
	}
}

func TestAlbumListErrorHasNoTotalCount(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	rr, req := makeHTTPMock(url.Values{"type": {"garbage"}}, f.admin)
	resp(f.contr.ServeGetAlbumListTwo).ServeHTTP(rr, req)
	require.Empty(t, rr.Header().Get("X-Total-Count"))
	require.NotContains(t, rr.Body.String(), "TotalCount")
}

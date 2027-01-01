//nolint:goconst
package lastfm_test

import (
	"context"
	"crypto/md5"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/lastfm"
	"go.senan.xyz/gonic/lastfm/mockclient"
	"go.senan.xyz/gonic/scrobble"
)

func TestArtistGetInfo(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, url.Values{"method": []string{"artist.getInfo"}, "api_key": []string{"apiKey1"}, "artist": []string{"Artist 1"}, "autocorrect": []string{"1"}}, r.URL.Query())

			require.Equal(t, "/2.0/", r.URL.Path)
			require.Equal(t, lastfm.BaseURL, "https://"+r.Host+r.URL.Path)

			w.WriteHeader(http.StatusOK)
			w.Write(mockclient.ArtistGetInfoResponse)
		}),
		func() (string, string, string, error) {
			return "apiKey1", "", "", nil
		},
	)

	actual, err := client.ArtistGetInfo("Artist 1")
	require.NoError(t, err)
	require.Equal(t, lastfm.Artist{
		XMLName: xml.Name{
			Local: "artist",
		},
		Name:       "Artist 1",
		MBID:       "366c1119-ec4f-4312-b729-a5637d148e3e",
		Streamable: "0",
		Stats: struct {
			Listeners string `xml:"listeners"`
			Playcount string `xml:"playcount"`
		}{
			Listeners: "1",
			Playcount: "2",
		},
		URL: "https://www.last.fm/music/Artist+1",
		Image: []lastfm.Image{
			{
				Size: "small",
				Text: "https://last.fm/artist-1-small.png",
			},
		},
		Bio: lastfm.ArtistBio{
			Published: "13 May 2023, 00:24",
			Summary:   "Summary",
			Content:   "Content",
		},
		Similar: struct {
			Artists []lastfm.Artist `xml:"artist"`
		}{
			Artists: []lastfm.Artist{
				{
					XMLName: xml.Name{
						Local: "artist",
					},
					Name: "Similar Artist 1",
					URL:  "https://www.last.fm/music/Similar+Artist+1",
					Image: []lastfm.Image{
						{
							Size: "small",
							Text: "https://last.fm/similar-artist-1-small.png",
						},
					},
				},
			},
		},
		Tags: struct {
			Tag []lastfm.ArtistTag `xml:"tag"`
		}{
			Tag: []lastfm.ArtistTag{
				{
					Name: "tag1",
					URL:  "https://www.last.fm/tag/tag1",
				},
			},
		},
	}, actual)
}

func TestArtistGetInfoClientRequestFails(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, url.Values{
				"method":      []string{"artist.getInfo"},
				"api_key":     []string{"apiKey1"},
				"artist":      []string{"Artist 1"},
				"autocorrect": []string{"1"},
			}, r.URL.Query())

			require.Equal(t, "/2.0/", r.URL.Path)
			require.Equal(t, lastfm.BaseURL, "https://"+r.Host+r.URL.Path)

			w.WriteHeader(http.StatusInternalServerError)
		}),
		func() (string, string, string, error) {
			return "apiKey1", "", "", nil
		},
	)

	actual, err := client.ArtistGetInfo("Artist 1")
	require.Error(t, err)
	require.Zero(t, actual)
}

func TestArtistGetTopTracks(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, url.Values{
				"method":  []string{"artist.getTopTracks"},
				"api_key": []string{"apiKey1"},
				"artist":  []string{"artist1"},
			}, r.URL.Query())

			require.Equal(t, "/2.0/", r.URL.Path)
			require.Equal(t, lastfm.BaseURL, "https://"+r.Host+r.URL.Path)

			w.WriteHeader(http.StatusOK)
			w.Write(mockclient.ArtistGetTopTracksResponse)
		}),
		func() (string, string, string, error) {
			return "apiKey1", "", "", nil
		},
	)

	actual, err := client.ArtistGetTopTracks("artist1")
	require.NoError(t, err)
	require.Equal(t, lastfm.TopTracks{
		Artist: "Artist 1",
		XMLName: xml.Name{
			Local: "toptracks",
		},
		Tracks: []lastfm.Track{
			{
				Image: []lastfm.Image{
					{
						Text: "https://last.fm/track-1-small.png",
						Size: "small",
					},
					{
						Text: "https://last.fm/track-1-large.png",
						Size: "large",
					},
				},
				Listeners: 2,
				MBID:      "fdfc47cb-69d3-4318-ba71-d54fbc20169a",
				Name:      "Track 1",
				PlayCount: 1,
				Rank:      1,
				URL:       "https://www.last.fm/music/Artist+1/_/Track+1",
				Artist: lastfm.TrackArtist{
					Name: "Artist 1",
					MBID: "366c1119-ec4f-4312-b729-a5637d148e3e",
					URL:  "https://www.last.fm/music/Artist+1",
				},
			},
			{
				Image: []lastfm.Image{
					{
						Text: "https://last.fm/track-2-small.png",
						Size: "small",
					},
					{
						Text: "https://last.fm/track-2-large.png",
						Size: "large",
					},
				},
				Listeners: 3,
				MBID:      "cf32e694-1ea6-4ba0-9e8b-d5f1950da9c8",
				Name:      "Track 2",
				PlayCount: 2,
				Rank:      2,
				URL:       "https://www.last.fm/music/Artist+1/_/Track+2",
				Artist: lastfm.TrackArtist{
					Name: "Artist 1",
					MBID: "366c1119-ec4f-4312-b729-a5637d148e3e",
					URL:  "https://www.last.fm/music/Artist+1",
				},
			},
		},
	}, actual)
}

func TestArtistGetTopTracksClientRequestFails(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, url.Values{
				"method":  []string{"artist.getTopTracks"},
				"api_key": []string{"apiKey1"},
				"artist":  []string{"artist1"},
			}, r.URL.Query())

			require.Equal(t, "/2.0/", r.URL.Path)
			require.Equal(t, lastfm.BaseURL, "https://"+r.Host+r.URL.Path)

			w.WriteHeader(http.StatusInternalServerError)
		}),
		func() (string, string, string, error) {
			return "apiKey1", "", "", nil
		},
	)

	actual, err := client.ArtistGetTopTracks("artist1")
	require.Error(t, err)
	require.Zero(t, actual)
}

func TestArtistGetSimilar(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, url.Values{
				"method":  []string{"artist.getSimilar"},
				"api_key": []string{"apiKey1"},
				"artist":  []string{"artist1"},
			}, r.URL.Query())

			require.Equal(t, "/2.0/", r.URL.Path)
			require.Equal(t, lastfm.BaseURL, "https://"+r.Host+r.URL.Path)

			w.WriteHeader(http.StatusOK)
			w.Write(mockclient.ArtistGetSimilarResponse)
		}),
		func() (string, string, string, error) {
			return "apiKey1", "", "", nil
		},
	)

	actual, err := client.ArtistGetSimilar("artist1")
	require.NoError(t, err)
	require.Equal(t, lastfm.SimilarArtists{
		XMLName: xml.Name{
			Local: "similarartists",
		},
		Artist: "Artist 1",
		Artists: []lastfm.Artist{
			{
				XMLName: xml.Name{
					Local: "artist",
				},
				Image: []lastfm.Image{
					{
						Text: "https://last.fm/artist-2-small.png",
						Size: "small",
					},
					{
						Text: "https://last.fm/artist-2-large.png",
						Size: "large",
					},
				},
				MBID: "d2addad9-3fc4-4ce8-9cd4-63f2a19bb922",
				Name: "Artist 2",
				Similar: struct {
					Artists []lastfm.Artist `xml:"artist"`
				}{},
				Streamable: "0",
				URL:        "https://www.last.fm/music/Artist+2",
			},
			{
				XMLName: xml.Name{
					Local: "artist",
				},
				Image: []lastfm.Image{
					{
						Text: "https://last.fm/artist-3-small.png",
						Size: "small",
					},
					{
						Text: "https://last.fm/artist-3-large.png",
						Size: "large",
					},
				},
				MBID: "dc95d067-df3e-4b83-a5fe-5ec773b1883f",
				Name: "Artist 3",
				Similar: struct {
					Artists []lastfm.Artist `xml:"artist"`
				}{},
				Streamable: "0",
				URL:        "https://www.last.fm/music/Artist+3",
			},
		},
	}, actual)
}

func TestArtistGetSimilarClientRequestFails(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, url.Values{
				"method":  []string{"artist.getSimilar"},
				"api_key": []string{"apiKey1"},
				"artist":  []string{"artist1"},
			}, r.URL.Query())

			require.Equal(t, "/2.0/", r.URL.Path)
			require.Equal(t, lastfm.BaseURL, "https://"+r.Host+r.URL.Path)

			w.WriteHeader(http.StatusInternalServerError)
		}),
		func() (string, string, string, error) {
			return "apiKey1", "", "", nil
		},
	)

	actual, err := client.ArtistGetSimilar("artist1")
	require.Error(t, err)
	require.Zero(t, actual)
}

func TestTrackGetSimilarTracks(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, url.Values{
				"method":  []string{"track.getSimilar"},
				"api_key": []string{"apiKey1"},
				"artist":  []string{"artist1"},
				"track":   []string{"track1"},
			}, r.URL.Query())

			require.Equal(t, "/2.0/", r.URL.Path)
			require.Equal(t, lastfm.BaseURL, "https://"+r.Host+r.URL.Path)

			w.WriteHeader(http.StatusOK)
			w.Write(mockclient.TrackGetSimilarResponse)
		}),
		func() (string, string, string, error) {
			return "apiKey1", "", "", nil
		},
	)

	actual, err := client.TrackGetSimilarTracks("artist1", "track1")

	require.NoError(t, err)
	require.Equal(t, lastfm.SimilarTracks{
		Artist: "Artist 1",
		Track:  "Track 1",
		XMLName: xml.Name{
			Local: "similartracks",
		},
		Tracks: []lastfm.Track{
			{
				Image: []lastfm.Image{
					{
						Text: "https://last.fm/track-1-small.png",
						Size: "small",
					},
					{
						Text: "https://last.fm/track-1-large.png",
						Size: "large",
					},
				},
				MBID:      "7096931c-bf82-4896-b1e7-42b60a0e16ea",
				Name:      "Track 1",
				PlayCount: 1,
				URL:       "https://www.last.fm/music/Artist+1/_/Track+1",
				Artist: lastfm.TrackArtist{
					Name: "Artist+1",
					MBID: "366c1119-ec4f-4312-b729-a5637d148e3e",
					URL:  "https://www.last.fm/music/Artist+1",
				},
			},
			{
				Image: []lastfm.Image{
					{
						Text: "https://last.fm/track-2-small.png",
						Size: "small",
					},
					{
						Text: "https://last.fm/track-2-large.png",
						Size: "large",
					},
				},
				MBID:      "2aff1321-149f-4000-8762-3468c917600c",
				Name:      "Track 2",
				PlayCount: 2,
				URL:       "https://www.last.fm/music/Artist+2/_/Track+2",
				Artist: lastfm.TrackArtist{
					Name: "Artist+2",
					MBID: "9842b07f-956b-4c36-8ce1-884b4b96254d",
					URL:  "https://www.last.fm/music/Artist+1",
				},
			},
		},
	}, actual)
}

func TestTrackGetSimilarTracksClientRequestFails(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, url.Values{
				"method":  []string{"track.getSimilar"},
				"api_key": []string{"apiKey1"},
				"artist":  []string{"artist1"},
				"track":   []string{"track1"},
			}, r.URL.Query())

			require.Equal(t, "/2.0/", r.URL.Path)
			require.Equal(t, lastfm.BaseURL, "https://"+r.Host+r.URL.Path)

			w.WriteHeader(http.StatusInternalServerError)
		}),
		func() (string, string, string, error) {
			return "apiKey1", "", "", nil
		},
	)

	actual, err := client.TrackGetSimilarTracks("artist1", "track1")
	require.Error(t, err)
	require.Zero(t, actual)
}

func TestGetSession(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, url.Values{
				"method":  []string{"auth.getSession"},
				"api_key": []string{"apiKey1"},
				"api_sig": []string{"b872a708a0b8b1d9fc1230b1cb6493f8"},
				"token":   []string{"token1"},
			}, r.URL.Query())

			require.Equal(t, "/2.0/", r.URL.Path)
			require.Equal(t, lastfm.BaseURL, "https://"+r.Host+r.URL.Path)

			w.WriteHeader(http.StatusOK)
			w.Write(mockclient.GetSessionResponse)
		}),
		func() (string, string, string, error) {
			return "apiKey1", "secret1", "", nil
		},
	)

	actual, err := client.GetSession("token1")
	require.NoError(t, err)
	require.Equal(t, "sessionKey1", actual)
}

func TestGetSessionClientRequestFails(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, url.Values{
				"method":  []string{"auth.getSession"},
				"api_key": []string{"apiKey1"},
				"api_sig": []string{"b872a708a0b8b1d9fc1230b1cb6493f8"},
				"token":   []string{"token1"},
			}, r.URL.Query())

			require.Equal(t, "/2.0/", r.URL.Path)
			require.Equal(t, lastfm.BaseURL, "https://"+r.Host+r.URL.Path)

			w.WriteHeader(http.StatusInternalServerError)
		}),
		func() (string, string, string, error) {
			return "apiKey1", "secret1", "", nil
		},
	)

	actual, err := client.GetSession("token1")

	require.Error(t, err)
	require.Zero(t, actual)
}

func TestScrobble(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPost, r.Method)
			require.Equal(t, url.Values{
				"album":       []string{"album1"},
				"albumArtist": []string{"artist1"},
				"api_key":     []string{"apiKey1"},
				"api_sig":     []string{"d235a0b911eb4923953f496c61a2a6af"},
				"artist":      []string{"trackArtist1"},
				"duration":    []string{"100"},
				"method":      []string{"track.Scrobble"},
				"sk":          []string{"lastFMSession1"},
				"mbid":        []string{"916b242d-d439-4ae4-a439-556eef99c06e"},
				"timestamp":   []string{"1691843641"},
				"track":       []string{"title1"},
				"trackNumber": []string{"1"},
			}, r.URL.Query())

			require.Equal(t, "/2.0/", r.URL.Path)
			require.Equal(t, lastfm.BaseURL, "https://"+r.Host+r.URL.Path)

			w.WriteHeader(http.StatusOK)
			w.Write(mockclient.ArtistGetTopTracksResponse)
		}),
		func() (apiKey string, secret string, language string, err error) {
			return "apiKey1", "secret1", "", nil
		},
	)

	user := db.User{
		LastFMSession: "lastFMSession1",
	}
	track := scrobble.Track{
		Track:         "title1",
		Artist:        "trackArtist1",
		Album:         "album1",
		AlbumArtist:   "artist1",
		TrackNumber:   1,
		Duration:      100 * time.Second,
		MusicBrainzID: "916b242d-d439-4ae4-a439-556eef99c06e",
	}

	stamp := time.Date(2023, 8, 12, 12, 34, 1, 200, time.UTC)

	err := client.Scrobble(t.Context(), user, track, stamp, true)
	require.NoError(t, err)
}

func TestScrobbleIgnored(t *testing.T) {
	t.Parallel()

	for code, later := range map[int]bool{0: false, 1: false, 2: false, 3: false, 4: true, 5: true} {
		client := lastfm.NewClientCustom(
			"agent",
			mockclient.New(t, func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `<lfm status="ok"><scrobbles accepted="0" ignored="1"><scrobble>
					<track corrected="0">title</track><artist corrected="0">artist</artist><timestamp>1</timestamp>
					<ignoredMessage code="%d"></ignoredMessage></scrobble></scrobbles></lfm>`, code)
			}),
			func() (string, string, string, error) { return "apiKey1", "secret1", "", nil },
		)
		err := client.Scrobble(t.Context(), db.User{LastFMSession: "session"}, scrobble.Track{}, time.Now(), true)
		if later {
			require.ErrorIs(t, err, scrobble.ErrLater)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestErrorsHideSession(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClient("agent", func() (string, string, string, error) { return "apiKey1", "secret1", "", nil })
	client.BaseURL = "http://127.0.0.1:0/"
	err := client.Scrobble(t.Context(), db.User{LastFMSession: "mySession"}, scrobble.Track{}, time.Now(), true)
	require.ErrorContains(t, err, "dial")
	require.NotContains(t, err.Error(), "mySession")
	require.NotContains(t, err.Error(), "apiKey1")
}

func TestScrobbleErrorsWithoutLastFMSession(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClient("agent", func() (apiKey string, secret string, language string, err error) {
		return "", "", "", nil
	})

	err := client.Scrobble(t.Context(), db.User{}, scrobble.Track{}, time.Now(), false)
	require.ErrorIs(t, err, lastfm.ErrNoUserSession)
}

func TestScrobbleFailsWithoutLastFMAPIKey(t *testing.T) {
	t.Parallel()

	user := db.User{
		LastFMSession: "lastFMSession1",
	}

	scrobbler := lastfm.NewClient("agent", func() (string, string, string, error) {
		return "", "", "", fmt.Errorf("no keys")
	})

	err := scrobbler.Scrobble(t.Context(), user, scrobble.Track{}, time.Now(), false)

	require.Error(t, err)
}

func TestGetParamSignature(t *testing.T) {
	t.Parallel()

	params := url.Values{}
	params.Add("ccc", "CCC")
	params.Add("bbb", "BBB")
	params.Add("aaa", "AAA")
	params.Add("ddd", "DDD")
	actual := lastfm.GetParamSignature(params, "secret")
	expected := fmt.Sprintf("%x", md5.Sum([]byte(
		"aaaAAAbbbBBBcccCCCdddDDDsecret",
	)))
	if actual != expected {
		t.Errorf("expected %x, got %s", expected, actual)
	}
}

func TestAlbumGetInfoContextAndEndpointOverride(t *testing.T) {
	t.Parallel()

	const customEndpoint = "https://shim.local:9549/2.0/"
	var seenMethods []string
	client := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "shim.local:9549", r.Host)
			require.Equal(t, "/2.0/", r.URL.Path)
			method := r.URL.Query().Get("method")
			seenMethods = append(seenMethods, method)
			w.WriteHeader(http.StatusOK)
			switch method {
			case "album.getInfo":
				fmt.Fprint(w, `<lfm status="ok"><album><name>Believe</name><tags><tag><name>Euro House</name></tag></tags></album></lfm>`)
			case "artist.getInfo":
				w.Write(mockclient.ArtistGetInfoResponse)
			case "track.getSimilar":
				w.Write(mockclient.TrackGetSimilarResponse)
			default:
				t.Fatalf("unexpected method %q", method)
			}
		}),
		func() (string, string, string, error) {
			return "apiKey1", "", "", nil
		},
	)
	client.BaseURL = customEndpoint
	require.True(t, client.IsConfigured())

	album, err := client.AlbumGetInfoContext(context.Background(), "Cher", "Believe")
	require.NoError(t, err)
	require.Equal(t, "Believe", album.Name)
	require.Len(t, album.Tags.Tag, 1)
	require.Equal(t, "Euro House", album.Tags.Tag[0].Name)

	artist, err := client.ArtistGetInfo("Artist 1")
	require.NoError(t, err)
	require.Equal(t, "Artist 1", artist.Name)

	similar, err := client.TrackGetSimilarTracks("Artist 1", "Track 1")
	require.NoError(t, err)
	require.Equal(t, "Track 1", similar.Track)
	require.Equal(t, []string{"album.getInfo", "artist.getInfo", "track.getSimilar"}, seenMethods)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = client.AlbumGetInfoContext(ctx, "Cher", "Believe")
	require.ErrorIs(t, err, context.Canceled)
}

func TestAPIErrorClassificationAndIsConfigured(t *testing.T) {
	t.Parallel()

	unconfigured := lastfm.NewClient("agent", func() (string, string, string, error) {
		return "", "", "", lastfm.ErrNotConfigured
	})
	require.False(t, unconfigured.IsConfigured())

	for _, tc := range []struct {
		code      uint
		transient bool
		auth      bool
	}{
		{code: 6, transient: false, auth: false},
		{code: 10, transient: false, auth: true},
		{code: 26, transient: false, auth: true},
		{code: 8, transient: true, auth: false},
		{code: 11, transient: true, auth: false},
		{code: 16, transient: true, auth: false},
		{code: 29, transient: true, auth: false},
	} {
		client := lastfm.NewClientCustom(
			"agent",
			mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				fmt.Fprintf(w, `<lfm status="failed"><error code="%d">err</error></lfm>`, tc.code)
			}),
			func() (string, string, string, error) { return "apiKey1", "", "", nil },
		)
		_, err := client.AlbumGetInfoContext(context.Background(), "Cher", "Believe")
		require.ErrorIs(t, err, lastfm.ErrLastFM)
		var apiErr *lastfm.APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, tc.code, apiErr.Code)
		require.Equal(t, tc.transient, apiErr.IsTransient())
		require.Equal(t, tc.auth, apiErr.IsAuthError())
	}

	// Non-2xx responses (401, 403, 429, 503) must fail even if the body contains success XML,
	// while a 403 carrying a Last.fm <error> body still decodes as a typed APIError.
	for _, status := range []int{
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusTooManyRequests,
		http.StatusServiceUnavailable,
	} {
		client := lastfm.NewClientCustom(
			"agent",
			mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				fmt.Fprint(w, `<lfm status="ok"><album><name>Believe</name><tags></tags></album></lfm>`)
			}),
			func() (string, string, string, error) { return "apiKey1", "", "", nil },
		)
		_, err := client.AlbumGetInfoContext(context.Background(), "Cher", "Believe")
		require.Error(t, err)
		require.NotErrorIs(t, err, lastfm.ErrLastFM)
	}

	authErrClient := lastfm.NewClientCustom(
		"agent",
		mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<lfm status="failed"><error code="10">Invalid API key</error></lfm>`)
		}),
		func() (string, string, string, error) { return "apiKey1", "", "", nil },
	)
	_, err := authErrClient.AlbumGetInfoContext(context.Background(), "Cher", "Believe")
	var authAPIErr *lastfm.APIError
	require.ErrorAs(t, err, &authAPIErr)
	require.Equal(t, uint(10), authAPIErr.Code)
	require.True(t, authAPIErr.IsAuthError())
}

func TestTrackGetRelations(t *testing.T) {
	t.Parallel()

	client := lastfm.NewClientCustom("agent", mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/2.0/", r.URL.Path)
		require.Equal(t, url.Values{
			"method": {"track.getRelations"}, "api_key": {"key"}, "source": {"genius"},
			"artist": {"JAY-Z"}, "track": {"Smile"}, "mbid": {"a"}, "albummbid": {"b"},
		}, r.URL.Query())
		fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
			<lfm status="ok"><relations artist="JAY-Z" track="Smile" mbid="a">
			<relation><type>samples</type><name>Love’s in Need of Love Today</name><artist>Stevie Wonder</artist><mbid>c</mbid><work/><source>musicbrainz</source><source>genius</source></relation>
			<relation><type>cover_of</type><name>Smile</name><artist/><mbid/><work>d</work><source>genius</source></relation>
			<work><mbid>d</mbid><name>Smile</name><cover>0</cover></work><work><mbid>e</mbid><name>Medley</name><cover>1</cover></work>
			<source><name>musicbrainz</name><status>ok</status></source>
			<source><name>genius</name><status>failed</status><retryafter>51840</retryafter></source>
			</relations></lfm>`)
	}), func() (string, string, string, error) { return "key", "", "", nil })

	relations, err := client.TrackGetRelations(t.Context(), "genius", "JAY-Z", "Smile", "a", "b")
	require.NoError(t, err)
	require.Equal(t, lastfm.Relations{
		Relations: []lastfm.Relation{
			{Type: "samples", Name: "Love’s in Need of Love Today", Artist: "Stevie Wonder", MBID: "c"},
			{Type: "cover_of", Name: "Smile", Work: "d"},
		},
		Works:   []lastfm.Work{{MBID: "d", Name: "Smile"}, {MBID: "e", Name: "Medley", Cover: true}},
		Sources: []lastfm.RelationSource{{Name: "musicbrainz", Status: "ok"}, {Name: "genius", Status: "failed", RetryAfter: 51840}},
	}, relations)
}

func TestClassical(t *testing.T) {
	t.Parallel()

	var query url.Values
	var body string
	client := lastfm.NewClientCustom("agent", mockclient.New(t, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><lfm status="ok">%s</lfm>`, body)
	}), func() (string, string, string, error) { return "key", "", "", nil })

	body = `<composer mbid="new" status="ok" incomplete="wikidata"><mbid>new</mbid><name>Erik Satie</name><sortname>Satie, Erik</sortname><born>1866-05-17</born>
		<classical>yes</classical><sign>tags</sign><sign>wikidata</sign><works><total>705</total></works><tag><name>classical</name><count>4</count></tag></composer>`
	info, err := client.ComposerGetInfo(t.Context(), "old")
	require.NoError(t, err)
	require.Equal(t, url.Values{"method": {"composer.getInfo"}, "api_key": {"key"}, "mbid": {"old"}}, query)
	require.Equal(t, lastfm.ComposerInfo{
		Lookup: lastfm.Lookup{Current: "new", Status: "ok", Incomplete: "wikidata"}, Named: lastfm.Named{MBID: "new", Name: "Erik Satie"},
		SortName: "Satie, Erik", Born: "1866-05-17", Classical: "yes", Signs: []string{"tags", "wikidata"},
	}, info)

	body = `<works mbid="a" status="ok" page="2" perPage="500" totalPages="2" total="715" updated="1798795818">
		<composer><mbid>a</mbid><name>Fryderyk Chopin</name><died>1849-10-17</died><begin>1817</begin><end>1849</end><period>Romantic music</period></composer>
		<work><mbid>b</mbid><name>Sonata no. 2</name><kind>piece</kind><set>Piano Sonata</set><number>2</number><key>B-flat minor</key>
			<numbers><catalogue>Opus</catalogue><number>op. 35</number></numbers><numbers><catalogue>Brown</catalogue><number>B. 114</number></numbers>
			<scoring>piano</scoring><begin>1839</begin><sources><key>musicbrainz</key><year>wikidata</year></sources><listed>1</listed></work>
		<work><mbid>c</mbid><name>Sonata no. 2: I. Grave</name><kind>movement</kind><parent>b</parent><position>1</position><numeral>I</numeral><part>Grave</part>
			<variant>arrangement</variant><variantof>d</variantof><arrangers><mbid>e</mbid><name>Someone</name></arrangers><status>fragment</status></work></works>`
	works, err := client.ComposerGetWorks(t.Context(), "a", 2)
	require.NoError(t, err)
	require.Equal(t, url.Values{"method": {"composer.getWorks"}, "api_key": {"key"}, "mbid": {"a"}, "page": {"2"}}, query)
	require.Equal(t, lastfm.Compositions{
		Lookup: lastfm.Lookup{Current: "a", Status: "ok"}, Total: 715, TotalPages: 2, Updated: 1798795818,
		Composer: lastfm.Composer{Named: lastfm.Named{MBID: "a", Name: "Fryderyk Chopin"}, Died: "1849-10-17", Begin: 1817, End: 1849, Periods: []string{"Romantic music"}},
		Works: []lastfm.Composition{
			{
				Named: lastfm.Named{MBID: "b", Name: "Sonata no. 2"}, Kind: "piece", Set: "Piano Sonata", Number: "2", Key: "B-flat minor",
				Numbers: []lastfm.CatalogueNumber{{Catalogue: "Opus", Number: "op. 35"}, {Catalogue: "Brown", Number: "B. 114"}},
				Scoring: []string{"piano"}, Begin: 1839, Sources: lastfm.Sources{Key: "musicbrainz", Year: "wikidata"}, Listed: true,
			},
			{
				Named: lastfm.Named{MBID: "c", Name: "Sonata no. 2: I. Grave"}, Kind: "movement", Parent: "b", Position: 1, Numeral: "I", Part: "Grave",
				Variant: "arrangement", VariantOf: "d", Arrangers: []lastfm.Named{{MBID: "e", Name: "Someone"}}, Status: []string{"fragment"},
			},
		},
	}, works)

	body = `<works mbid="a" status="working" retryafter="84" done="600" total="8441"></works>`
	works, err = client.WorkGetInfo(t.Context(), "a")
	require.NoError(t, err)
	require.Equal(t, "work.getInfo", query.Get("method"))
	require.Equal(t, lastfm.Compositions{Lookup: lastfm.Lookup{Current: "a", Status: "working", RetryAfter: 84}, Done: 600, Total: 8441}, works)

	body = `<description mbid="a" status="ok"><text>A set of three nocturnes</text><title>Nocturnes, Op. 9 (Chopin)</title><url>https://example.com</url>
		<source>wikipedia</source><license>CC BY-SA 4.0</license><work><mbid>b</mbid><name>Nocturnes, op. 9</name></work></description>`
	description, err := client.WorkGetDescription(t.Context(), "a")
	require.NoError(t, err)
	require.Equal(t, "work.getDescription", query.Get("method"))
	require.Equal(t, lastfm.WorkDescription{
		Lookup: lastfm.Lookup{Current: "a", Status: "ok"}, Text: "A set of three nocturnes", Title: "Nocturnes, Op. 9 (Chopin)", URL: "https://example.com",
		Source: "wikipedia", License: "CC BY-SA 4.0", Work: lastfm.Named{MBID: "b", Name: "Nocturnes, op. 9"},
	}, description)

	body = `<performers mbid="a" status="ok"><recording><mbid>b</mbid><name>Requiem</name>
		<performer><mbid>c</mbid><name>José van Dam</name><sortname>van Dam, José</sortname><role>voice</role><plays>bass</plays><solo>1</solo></performer>
		<composer><mbid>d</mbid><name>Mozart</name></composer><begin>1975-09-27</begin><end>1975-09-28</end><place>Berlin</place></recording></performers>`
	performers, err := client.AlbumGetPerformers(t.Context(), "a")
	require.NoError(t, err)
	require.Equal(t, "album.getPerformers", query.Get("method"))
	require.Equal(t, []lastfm.Recording{{
		Named: lastfm.Named{MBID: "b", Name: "Requiem"}, Begin: "1975-09-27", End: "1975-09-28", Place: "Berlin",
		Performers: []lastfm.Performer{{Named: lastfm.Named{MBID: "c", Name: "José van Dam"}, SortName: "van Dam, José", Role: "voice", Plays: []string{"bass"}, Solo: true}},
	}}, performers.Recordings)

	body = `<incipits updated="1798818113"><incipit><mbid>a</mbid><status>ok</status><format>pae</format><notation>@clef:C-1
@data:4C</notation><voice>vl 1</voice><of>c</of><source>RISM</source><url>https://example.com</url><license>CC BY 3.0</license></incipit>
		<incipit><mbid>b</mbid><status>none</status></incipit></incipits>`
	incipits, err := client.WorkGetIncipits(t.Context(), []string{"a", "b"})
	require.NoError(t, err)
	require.Equal(t, url.Values{"method": {"work.getIncipits"}, "api_key": {"key"}, "mbid": {"a,b"}}, query)
	require.Equal(t, lastfm.Incipits{Updated: 1798818113, Incipits: []lastfm.Incipit{
		{MBID: "a", Status: "ok", Format: "pae", Notation: "@clef:C-1\n@data:4C", Voice: "vl 1", Of: "c", Source: "RISM", URL: "https://example.com", License: "CC BY 3.0"},
		{MBID: "b", Status: "none"},
	}}, incipits)
}

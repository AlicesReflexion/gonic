package lastfm

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/microcosm-cc/bluemonday"
	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/scrobble"
	"golang.org/x/net/html"
	"golang.org/x/time/rate"
)

var (
	ErrLastFM        = errors.New("last.fm error")
	ErrNoUserSession = errors.New("no lastfm user session present")
	ErrNotConfigured = errors.New("lastfm not configured")
)

// APIError is an error returned inside a Last.fm XML response body.
type APIError struct {
	Code    uint
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s (code %d)", e.Message, e.Code)
}

func (e *APIError) Unwrap() error {
	return ErrLastFM
}

// why a scrobble was ignored
const (
	ignoredTooNew     = 4
	ignoredDailyLimit = 5
)

// Is makes invalid parameters (6) a scrobble.ErrRejected
func (e *APIError) Is(target error) bool {
	return target == scrobble.ErrRejected && e.Code == 6
}

// IsTransient reports whether the Last.fm error code indicates a temporary
// condition that may succeed on retry (8 Operation failed, 11 Service offline,
// 16 Temporary error, 29 Rate limit exceeded).
func (e *APIError) IsTransient() bool {
	switch e.Code {
	case 8, 11, 16, 29:
		return true
	default:
		return false
	}
}

// IsAuthError reports whether the Last.fm error code indicates an invalid or
// suspended API key (10 Invalid API key, 26 Suspended API key).
func (e *APIError) IsAuthError() bool {
	return e.Code == 10 || e.Code == 26
}

// SettingsFunc returns the api credentials and the optional language for localized info.
type SettingsFunc func() (apiKey, secret, language string, err error)

type Client struct {
	userAgent  string
	httpClient *http.Client
	settings   SettingsFunc
	BaseURL    string
	Limiter    *rate.Limiter
}

func NewClient(userAgent string, settings SettingsFunc) *Client {
	return NewClientCustom(userAgent, http.DefaultClient, settings)
}

func NewClientCustom(userAgent string, httpClient *http.Client, settings SettingsFunc) *Client {
	return &Client{
		userAgent:  userAgent,
		httpClient: httpClient,
		settings:   settings,
		BaseURL:    BaseURL,
		Limiter:    rate.NewLimiter(rate.Every(time.Second/5), 1),
	}
}

func (c *Client) IsConfigured() bool {
	if c == nil || c.settings == nil {
		return false
	}
	apiKey, _, _, err := c.settings()
	return err == nil && apiKey != ""
}

const (
	BaseURL = "https://ws.audioscrobbler.com/2.0/"
)

func (c *Client) ArtistGetInfo(artistName string) (Artist, error) {
	apiKey, _, language, err := c.settings()
	if err != nil {
		return Artist{}, fmt.Errorf("get settings: %w", err)
	}

	params := url.Values{}
	params.Add("method", "artist.getInfo")
	params.Add("api_key", apiKey)
	params.Add("artist", artistName)
	params.Add("autocorrect", "1")
	if language != "" {
		params.Add("lang", language)
	}

	resp, err := c.makeRequest(http.MethodGet, params)
	if err != nil {
		return Artist{}, fmt.Errorf("make request: %w", err)
	}

	return resp.Artist, nil
}

func (c *Client) AlbumGetInfo(artistName, albumName string) (Album, error) {
	return c.AlbumGetInfoContext(context.Background(), artistName, albumName)
}

func (c *Client) AlbumGetInfoContext(ctx context.Context, artistName, albumName string) (Album, error) {
	apiKey, _, language, err := c.settings()
	if err != nil {
		return Album{}, fmt.Errorf("get settings: %w", err)
	}

	params := url.Values{}
	params.Add("method", "album.getInfo")
	params.Add("api_key", apiKey)
	params.Add("artist", artistName)
	params.Add("album", albumName)
	params.Add("autocorrect", "1")
	if language != "" {
		params.Add("lang", language)
	}

	resp, err := c.makeRequestContext(ctx, http.MethodGet, params)
	if err != nil {
		return Album{}, fmt.Errorf("make request: %w", err)
	}

	return resp.Album, nil
}

func (c *Client) ArtistGetTopTracks(artistName string) (TopTracks, error) {
	apiKey, _, _, err := c.settings()
	if err != nil {
		return TopTracks{}, fmt.Errorf("get settings: %w", err)
	}

	params := url.Values{}
	params.Add("method", "artist.getTopTracks")
	params.Add("api_key", apiKey)
	params.Add("artist", artistName)

	resp, err := c.makeRequest(http.MethodGet, params)
	if err != nil {
		return TopTracks{}, fmt.Errorf("make request: %w", err)
	}
	return resp.TopTracks, nil
}

func (c *Client) TrackGetSimilarTracks(artistName, trackName string) (SimilarTracks, error) {
	apiKey, _, _, err := c.settings()
	if err != nil {
		return SimilarTracks{}, fmt.Errorf("get settings: %w", err)
	}

	params := url.Values{}
	params.Add("method", "track.getSimilar")
	params.Add("api_key", apiKey)
	params.Add("track", trackName)
	params.Add("artist", artistName)

	resp, err := c.makeRequest(http.MethodGet, params)
	if err != nil {
		return SimilarTracks{}, fmt.Errorf("make request: %w", err)
	}
	return resp.SimilarTracks, nil
}

// TrackGetRelations returns the songs that a song samples, covers and so on, as one source knows them.
// mbid and albumMBID can be empty
func (c *Client) TrackGetRelations(ctx context.Context, source, artistName, trackName, mbid, albumMBID string) (Relations, error) {
	apiKey, _, _, err := c.settings()
	if err != nil {
		return Relations{}, fmt.Errorf("get settings: %w", err)
	}

	params := url.Values{}
	params.Add("method", "track.getRelations")
	params.Add("api_key", apiKey)
	params.Add("source", source)
	params.Add("artist", artistName)
	params.Add("track", trackName)
	params.Add("mbid", mbid)
	params.Add("albummbid", albumMBID)

	resp, err := c.makeRequestContext(ctx, http.MethodGet, params)
	if err != nil {
		return Relations{}, fmt.Errorf("make request: %w", err)
	}
	return resp.Relations, nil
}

func (c *Client) ArtistGetSimilar(artistName string) (SimilarArtists, error) {
	apiKey, _, _, err := c.settings()
	if err != nil {
		return SimilarArtists{}, fmt.Errorf("get settings: %w", err)
	}

	params := url.Values{}
	params.Add("method", "artist.getSimilar")
	params.Add("api_key", apiKey)
	params.Add("artist", artistName)

	resp, err := c.makeRequest(http.MethodGet, params)
	if err != nil {
		return SimilarArtists{}, fmt.Errorf("making similar artists GET:  %w", err)
	}
	return resp.SimilarArtists, nil
}

func (c *Client) UserGetLovedTracks(userName string) (LovedTracks, error) {
	apiKey, _, _, err := c.settings()
	if err != nil {
		return LovedTracks{}, fmt.Errorf("get settings: %w", err)
	}

	params := url.Values{}
	params.Add("method", "user.getLovedTracks")
	params.Add("api_key", apiKey)
	params.Add("user", userName)

	var (
		page  = 1
		limit = 1000
	)

	var loved LovedTracks
	for {
		params.Set("page", fmt.Sprint(page))
		params.Set("limit", fmt.Sprint(limit))

		resp, err := c.makeRequest(http.MethodGet, params)
		if err != nil {
			return LovedTracks{}, fmt.Errorf("making user get loved tracks GET:  %w", err)
		}

		loved.Tracks = append(loved.Tracks, resp.LovedTracks.Tracks...)
		if len(resp.LovedTracks.Tracks) < limit {
			break
		}

		page++
	}

	return loved, nil
}

func (c *Client) GetSession(token string) (string, error) {
	apiKey, secret, _, err := c.settings()
	if err != nil {
		return "", fmt.Errorf("get settings: %w", err)
	}

	params := url.Values{}
	params.Add("method", "auth.getSession")
	params.Add("api_key", apiKey)
	params.Add("token", token)
	params.Add("api_sig", GetParamSignature(params, secret))

	resp, err := c.makeRequest(http.MethodGet, params)
	if err != nil {
		return "", fmt.Errorf("make request: %w", err)
	}
	return resp.Session.Key, nil
}

// the placeholder star image, served from a few different hosts
const lastfmPlaceholderImage = "2a96cbd8b46e442fc41c2b86b821562f"

func (c *Client) StealArtistImage(artistURL string) (string, error) {
	resp, err := httpGetRetry(c.httpClient, artistURL, 3) //nolint:gosec
	if err != nil {
		return "", fmt.Errorf("get artist url: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("get artist url: %s", resp.Status)
	}

	node, err := html.Parse(resp.Body)
	if err != nil {
		return "", fmt.Errorf("parse html: %w", err)
	}

	var imageURL string
	for n := range node.Descendants() {
		if n.Type == html.ElementNode && n.Data == "meta" && htmlAttr(n, "property") == "og:image" {
			imageURL = htmlAttr(n, "content")
			break
		}
	}
	if strings.Contains(imageURL, lastfmPlaceholderImage) {
		return "", nil
	}

	return imageURL, nil
}

func htmlAttr(n *html.Node, key string) string {
	for _, attr := range n.Attr {
		if attr.Key == key {
			return attr.Val
		}
	}
	return ""
}

func httpGetRetry(client *http.Client, url string, attempts int) (*http.Response, error) {
	var resp *http.Response
	var err error
	for i := range attempts {
		if i > 0 {
			if resp != nil {
				resp.Body.Close()
			}
			time.Sleep(time.Duration(i) * 2 * time.Second)
		}
		resp, err = client.Get(url) //nolint:gosec
		if err == nil && resp.StatusCode/100 != 5 {
			return resp, nil
		}
	}
	return resp, err
}

func (c *Client) IsUserAuthenticated(user db.User) bool {
	return user.LastFMSession != ""
}

func (c *Client) Name() string {
	return "lastfm"
}

func (c *Client) Scrobble(ctx context.Context, user db.User, track scrobble.Track, stamp time.Time, submission bool) error {
	apiKey, secret, _, err := c.settings()
	if err != nil {
		return fmt.Errorf("get settings: %w", err)
	}
	if !c.IsUserAuthenticated(user) {
		return ErrNoUserSession
	}

	params := url.Values{}
	if submission {
		params.Add("method", "track.Scrobble")
		params.Add("timestamp", strconv.Itoa(int(stamp.Unix()))) // last.fm wants the timestamp in seconds
	} else {
		params.Add("method", "track.updateNowPlaying")
	}

	params.Add("artist", track.Artist)
	params.Add("track", track.Track)
	params.Add("trackNumber", strconv.Itoa(int(track.TrackNumber)))
	params.Add("album", track.Album)
	params.Add("albumArtist", track.AlbumArtist)
	params.Add("duration", strconv.Itoa(int(track.Duration.Seconds())))

	if track.MusicBrainzID != "" {
		params.Add("mbid", track.MusicBrainzID)
	}

	params.Add("sk", user.LastFMSession)
	params.Add("api_key", apiKey)
	params.Add("api_sig", GetParamSignature(params, secret))

	resp, err := c.makeRequestContext(ctx, http.MethodPost, params)
	if err != nil {
		return err
	}
	// the other codes are about the track itself
	switch ignored := resp.Scrobbles.Scrobble.IgnoredMessage; ignored.Code {
	case ignoredTooNew, ignoredDailyLimit:
		return fmt.Errorf("%w: ignored with code %d: %w", ErrLastFM, ignored.Code, scrobble.ErrLater)
	}
	return nil
}

func (c *Client) LoveTrack(user *db.User, track *db.Track) error {
	apiKey, secret, _, err := c.settings()
	if err != nil {
		return fmt.Errorf("get settings: %w", err)
	}
	if !c.IsUserAuthenticated(*user) {
		return ErrNoUserSession
	}

	params := url.Values{}
	params.Add("method", "track.love")
	params.Add("track", track.TagTitle)
	params.Add("artist", track.TagTrackArtist)
	params.Add("api_key", apiKey)
	params.Add("sk", user.LastFMSession)
	params.Add("api_sig", GetParamSignature(params, secret))

	_, err = c.makeRequest(http.MethodPost, params)
	return err
}

func (c *Client) GetCurrentUser(user *db.User) (User, error) {
	apiKey, secret, _, err := c.settings()
	if err != nil {
		return User{}, fmt.Errorf("get settings: %w", err)
	}
	if !c.IsUserAuthenticated(*user) {
		return User{}, ErrNoUserSession
	}

	params := url.Values{}
	params.Add("method", "user.getInfo")
	params.Add("api_key", apiKey)
	params.Add("sk", user.LastFMSession)
	params.Add("api_sig", GetParamSignature(params, secret))

	resp, err := c.makeRequest(http.MethodGet, params)
	if err != nil {
		return User{}, fmt.Errorf("make request: %w", err)
	}
	return resp.User, nil
}

func (c *Client) makeRequest(method string, params url.Values) (LastFM, error) {
	return c.makeRequestContext(context.Background(), method, params)
}

func (c *Client) makeRequestContext(ctx context.Context, method string, params url.Values) (LastFM, error) {
	if err := c.Limiter.Wait(ctx); err != nil {
		return LastFM{}, fmt.Errorf("rate limit: %w", err)
	}
	return c.send(ctx, method, params)
}

func (c *Client) send(ctx context.Context, method string, params url.Values) (LastFM, error) {
	endpoint := c.BaseURL
	if endpoint == "" {
		endpoint = BaseURL
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return LastFM{}, fmt.Errorf("create request: %w", err)
	}

	req.URL.RawQuery = params.Encode()
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.httpClient.Do(req)
	if urlErr := (*url.Error)(nil); errors.As(err, &urlErr) {
		err = urlErr.Err // without the URL, which has the user's session
	}
	if err != nil {
		return LastFM{}, fmt.Errorf("get: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
		return LastFM{}, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	var lastfm LastFM
	if err := xml.NewDecoder(resp.Body).Decode(&lastfm); err != nil {
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			return LastFM{}, fmt.Errorf("unexpected status %d: %w", resp.StatusCode, err)
		}
		return LastFM{}, fmt.Errorf("decoding: %w", err)
	}

	if lastfm.Error.Code != 0 {
		return LastFM{}, &APIError{Code: lastfm.Error.Code, Message: lastfm.Error.Value}
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return LastFM{}, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	if lastfm.Status != "" && !strings.EqualFold(lastfm.Status, "ok") {
		return LastFM{}, fmt.Errorf("unexpected lastfm status %q", lastfm.Status)
	}
	return lastfm, nil
}

func GetParamSignature(params url.Values, secret string) string {
	// the parameters must be in order before hashing
	paramKeys := make([]string, 0, len(params))
	for k := range params {
		paramKeys = append(paramKeys, k)
	}
	sort.Strings(paramKeys)
	var toHash strings.Builder
	for _, k := range paramKeys {
		toHash.WriteString(k)
		toHash.WriteString(params[k][0])
	}
	toHash.WriteString(secret)
	hash := md5.Sum([]byte(toHash.String()))
	return hex.EncodeToString(hash[:])
}

var doublePuncExpr = regexp.MustCompile(`\.\s+\.\s+`)
var licenceExpr = regexp.MustCompile(`(?i)\buser-contributed text.*`)
var readMoreExpr = regexp.MustCompile(`(?i)\bread more on.*`)

var bluemondayPolicy = bluemonday.StrictPolicy() //nolint:gochecknoglobals

func CleanText(text string) string {
	text = bluemondayPolicy.Sanitize(text)
	text = html.UnescapeString(text)
	text = licenceExpr.ReplaceAllString(text, "")
	text = readMoreExpr.ReplaceAllString(text, "")
	text = doublePuncExpr.ReplaceAllString(text, ". ")
	text = strings.ReplaceAll(text, " .", ".")
	text = strings.Join(strings.Fields(text), " ")
	text = strings.TrimSpace(text)
	return text
}

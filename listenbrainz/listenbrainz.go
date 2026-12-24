package listenbrainz

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"time"

	"golang.org/x/time/rate"

	"go.senan.xyz/gonic"
	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/scrobble"
)

const (
	BaseURL = "https://api.listenbrainz.org"

	submitPath           = "/1/submit-listens"
	listenTypeSingle     = "single"
	listenTypePlayingNow = "playing_now"

	maxAnswer = 1 << 20
)

var ErrListenBrainz = errors.New("listenbrainz error")

type Client struct {
	userAgent  string
	httpClient *http.Client
	limiter    *rate.Limiter
}

func NewClient(userAgent string) *Client {
	// disable post-quantum key exchange (Kyber) to avoid "connection reset by peer" errors.
	// listenbrainz's server can't handle the larger TLS ClientHello
	// https://github.com/golang/go/issues/70139
	return NewClientCustom(userAgent, &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion:       tls.VersionTLS12,
				CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384},
			},
		},
	})
}

func NewClientCustom(userAgent string, httpClient *http.Client) *Client {
	// it allows 30 requests in 10 seconds, which a queue of plays could go over
	return &Client{userAgent: userAgent, httpClient: httpClient, limiter: rate.NewLimiter(2, 10)}
}

func (c *Client) IsUserAuthenticated(user db.User) bool {
	return user.ListenBrainzURL != "" && user.ListenBrainzToken != ""
}

func (c *Client) Name() string {
	return "listenbrainz"
}

func (c *Client) Scrobble(ctx context.Context, user db.User, track scrobble.Track, stamp time.Time, submission bool) error {
	payload := &Payload{
		TrackMetadata: &TrackMetadata{
			AdditionalInfo: &AdditionalInfo{
				TrackNumber:      int(track.TrackNumber),
				RecordingMBID:    track.MusicBrainzID,
				ReleaseMBID:      track.MusicBrainzReleaseID,
				Duration:         int(track.Duration.Seconds()),
				SubmissionClient: gonic.Name,
			},
			ArtistName:  track.Artist,
			TrackName:   track.Track,
			ReleaseName: track.Album,
		},
	}
	listen := Scrobble{
		Payload: []*Payload{payload},
	}

	if submission && len(listen.Payload) > 0 {
		listen.ListenType = listenTypeSingle
		listen.Payload[0].ListenedAt = int(stamp.Unix())
	} else {
		listen.ListenType = listenTypePlayingNow
	}

	var payloadBuf bytes.Buffer
	if err := json.NewEncoder(&payloadBuf).Encode(listen); err != nil {
		return err
	}

	submitURL := fmt.Sprintf("%s%s", user.ListenBrainzURL, submitPath)
	authHeader := fmt.Sprintf("Token %s", user.ListenBrainzToken)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, submitURL, &payloadBuf)
	if err != nil {
		return fmt.Errorf("create submit request: %w", err)
	}

	req.Header.Add("User-Agent", c.userAgent)
	req.Header.Add("Content-Type", "application/json")
	req.Header.Add("Authorization", authHeader)

	if err := c.limiter.Wait(ctx); err != nil {
		return fmt.Errorf("wait for limiter: %w", err)
	}
	resp, err := c.httpClient.Do(req) //nolint:gosec // user configures their own listenbrainz instance url
	if err != nil {
		return fmt.Errorf("http post: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxAnswer)) // if it is cut short, the status still counts
	resp.Body = io.NopCloser(bytes.NewReader(body))

	// something in front of the service may answer for it, like a proxy while the service is down
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("unauthorized: %w", ErrListenBrainz)
	case resp.StatusCode >= 400:
		respBytes, _ := httputil.DumpResponse(resp, true)
		log.Printf("received bad listenbrainz response:\n%s", string(respBytes))
		if resp.StatusCode == http.StatusBadRequest && json.Valid(body) {
			return fmt.Errorf(">= 400: %d: %w: %w", resp.StatusCode, ErrListenBrainz, scrobble.ErrRejected)
		}
		return fmt.Errorf(">= 400: %d: %w", resp.StatusCode, ErrListenBrainz)
	case bytes.HasPrefix(bytes.TrimSpace(body), []byte("<")):
		return fmt.Errorf("answered with a web page: %w: %w", ErrListenBrainz, scrobble.ErrLater)
	}
	return nil
}

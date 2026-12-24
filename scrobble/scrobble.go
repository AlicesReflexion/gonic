package scrobble

import (
	"context"
	"errors"
	"time"

	"go.senan.xyz/gonic/db"
)

// ErrRejected means that a service doesn't want a track, so there is no point in sending it again
var ErrRejected = errors.New("track rejected")

type Track struct {
	Track                string
	Artist               string
	Album                string
	AlbumArtist          string
	TrackNumber          uint
	Duration             time.Duration
	MusicBrainzID        string
	MusicBrainzReleaseID string
}

type Scrobbler interface {
	Name() string
	IsUserAuthenticated(user db.User) bool
	Scrobble(ctx context.Context, user db.User, track Track, stamp time.Time, submission bool) error
}

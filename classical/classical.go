// Package classical finds the compositions that songs perform. In classical music the piece matters more than
// the album, so it also gets everything else that the composers in the library wrote.
//
// Package relations already knows which work on MusicBrainz a song performs, mostly a movement. This package
// asks the Last.fm shim about the rest:
//
//  1. whether the composers of songs that look like classical music are classical composers
//  2. all works of those who are. that links most songs to a piece, see resolver
//  3. works that aren't in the catalogue of their composer, like arrangements, or whose composer isn't in the
//     tags. their composers go back to 1
//  4. who plays on albums with classical pieces
//
// Like the relations, this goes on by itself in the background. What to ask about is worked out from the
// library and stored in the database, newest albums first, and so is when to ask again.
package classical

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/lastfm"
)

const (
	requestTimeout = 2 * time.Minute // it can take the shim a while when MusicBrainz is busy

	// how long a question waits after it failed. doubles with each failure
	minRetry = time.Minute
	maxRetry = time.Hour

	// after this many failures in a row it's not about the question, so everything gets a pause
	maxFailures  = 5
	failurePause = time.Minute

	// how long an answer is good for. the shim keeps its own for 30 days, and has the old one until there is a
	// new one
	catalogueAge  = 31 * 24 * time.Hour
	staleRetry    = 24 * time.Hour
	incompleteAge = 7 * time.Hour // without Wikidata, which the shim asks again after 6 hours
	otherAge      = 90 * 24 * time.Hour

	// how many catalogues the shim is asked to load at once. it takes them one after the other, and one for a
	// new album shouldn't have to wait for many
	maxLoading = 3

	idlePause    = 15 * time.Second
	scanPause    = 5 * time.Second
	dbErrorPause = 30 * time.Second
	planInterval = 15 * time.Second // while there is something to ask
	planMaxAge   = 6 * time.Hour    // some changes, like the genres of an admin, don't tell
)

// Asker is a lastfm.Client
type Asker interface {
	ComposerGetInfo(ctx context.Context, mbid string) (lastfm.ComposerInfo, error)
	ComposerGetWorks(ctx context.Context, mbid string, page int) (lastfm.Compositions, error)
	WorkGetInfo(ctx context.Context, mbid string) (lastfm.Compositions, error)
	AlbumGetPerformers(ctx context.Context, mbid string) (lastfm.Performers, error)
}

// Relations is a relations.Finder, which this needs the works of songs from
type Relations interface {
	IsStarted() (bool, error)
	Answers() int64
}

// Finder finds the pieces of songs, for as long as songs have works
type Finder struct {
	dbc        *db.DB
	db         *sql.DB
	asker      Asker
	relations  Relations
	isScanning func() bool
	kick       chan struct{}

	planMu   sync.Mutex
	outdated atomic.Bool // there are changes that the plan doesn't know about
	planned  planState

	failures    int // in a row
	pausedUntil atomic.Pointer[time.Time]
}

// planState is what the plan was made from
type planState struct {
	time    time.Time
	scan    string
	answers int64
}

func New(dbc *db.DB, asker Asker, relations Relations, isScanning func() bool) *Finder {
	f := &Finder{dbc: dbc, db: dbc.DB.DB(), asker: asker, relations: relations, isScanning: isScanning, kick: make(chan struct{}, 1)}
	f.outdated.Store(true)
	return f
}

// Run asks until ctx is done
func (f *Finder) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		pause, err := f.step(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("error finding classical pieces: %v", err)
			pause = dbErrorPause
		}
		select {
		case <-ctx.Done():
		case <-f.kick:
		case <-time.After(pause):
		}
	}
	return ctx.Err()
}

// step asks the next question, and returns how long to wait before calling it again. an error is one of the
// database
func (f *Finder) step(ctx context.Context) (time.Duration, error) {
	if started, err := f.relations.IsStarted(); err != nil || !started {
		return idlePause, err
	}
	// a scan has more important things to write
	if f.isScanning() {
		return scanPause, nil
	}
	if _, err := f.planIfNeeded(ctx, planInterval); err != nil {
		return 0, err
	}
	if until := f.pausedUntil.Load(); until != nil && time.Now().Before(*until) {
		return min(time.Until(*until), idlePause), nil
	}
	q, err := f.next(ctx, time.Now())
	if err != nil {
		return 0, fmt.Errorf("get next question: %w", err)
	}
	if q == nil {
		if planned, err := f.planIfNeeded(ctx, 0); planned || err != nil {
			return 0, err // the last answer can lead to more
		}
		return idlePause, nil
	}
	if err := f.ask(ctx, *q); err != nil {
		return 0, err
	}
	return 0, nil
}

// planIfNeeded plans if something changed, and the last plan is older than the interval. it returns whether it did
func (f *Finder) planIfNeeded(ctx context.Context, interval time.Duration) (bool, error) {
	scan, err := f.dbc.GetSetting(db.LastScanTime)
	if err != nil {
		return false, fmt.Errorf("get last scan time: %w", err)
	}
	now := planState{time: time.Now(), scan: scan, answers: f.relations.Answers()}
	age := now.time.Sub(f.planned.time)
	isOutdated := f.outdated.Load() || now.scan != f.planned.scan || now.answers != f.planned.answers || age > planMaxAge
	if !isOutdated || age < interval {
		return false, nil
	}
	f.outdated.Store(false)
	if err := f.plan(ctx); err != nil {
		f.outdated.Store(true)
		return false, fmt.Errorf("plan: %w", err)
	}
	f.planned = now
	return true, nil
}

// SetManual stores whether a composer is one of classical music according to an admin. nil leaves it to the
// shim and the library again
func (f *Finder) SetManual(ctx context.Context, composerID int, classical *bool) error {
	if _, err := f.db.ExecContext(ctx, `UPDATE composers SET manual=? WHERE id=?`, classical, composerID); err != nil {
		return fmt.Errorf("update composer: %w", err)
	}
	if err := f.plan(ctx); err != nil {
		return fmt.Errorf("plan: %w", err)
	}
	f.wake()
	return nil
}

func (f *Finder) wake() {
	select {
	case f.kick <- struct{}{}:
	default:
	}
}

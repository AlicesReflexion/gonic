package scrobble

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"go.senan.xyz/gonic/db"
)

const (
	requestTimeout = time.Minute

	// how long to wait after a failure. doubles with each one
	minWait = 30 * time.Second
	maxWait = time.Hour

	// maxAge is when to give up. Last.fm doesn't take anything older either
	maxAge = 14 * 24 * time.Hour
)

// errNoAccount is for users that unlinked theirs. to link it again they have to do that first, so keep
// what is in the queue
var errNoAccount = errors.New("no account linked")

// Queue tells services about plays in the background. it is stored in the database, so nothing gets
// lost if a service or the server is down for a while
type Queue struct {
	dbc        *db.DB
	scrobblers []Scrobbler
	kicks      []chan struct{} // one for each scrobbler
}

func NewQueue(dbc *db.DB, scrobblers []Scrobbler) *Queue {
	q := &Queue{dbc: dbc, scrobblers: scrobblers}
	for range scrobblers {
		q.kicks = append(q.kicks, make(chan struct{}, 1))
	}
	return q
}

// Add queues a track for every service the user has. call Kick once the transaction is committed
func (q *Queue) Add(ctx context.Context, tx *sql.Tx, user *db.User, track Track, stamp time.Time, submission bool) error {
	now := time.Now()
	encoded, err := json.Marshal(track)
	if err != nil {
		return fmt.Errorf("encode track: %w", err)
	}
	if !submission {
		// only one track plays at a time
		if _, err := tx.ExecContext(ctx, `DELETE FROM scrobble_queue WHERE user_id=? AND NOT submission`, user.ID); err != nil {
			return fmt.Errorf("delete last playing: %w", err)
		}
	}
	for _, s := range q.scrobblers {
		if !s.IsUserAuthenticated(*user) || track.Track == "" || (!submission && nowPlayingEnded(track, stamp, now)) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO scrobble_queue (user_id, service, track, time, submission, created) VALUES (?, ?, ?, ?, ?, ?)`,
			user.ID, s.Name(), string(encoded), stamp.UnixMilli(), submission, now.UnixMilli()); err != nil {
			return fmt.Errorf("add to queue: %w", err)
		}
	}
	return nil
}

func nowPlayingEnded(track Track, started, now time.Time) bool {
	duration := track.Duration
	if duration <= 0 {
		duration = time.Minute // not known
	}
	return now.After(started.Add(duration))
}

// Kick has Run look for new tracks
func (q *Queue) Kick() {
	for _, kick := range q.kicks {
		select {
		case kick <- struct{}{}:
		default:
		}
	}
}

// Run sends what is in the queue until ctx is done
func (q *Queue) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	for i, s := range q.scrobblers {
		wg.Go(func() { q.run(ctx, s, q.kicks[i]) })
	}
	wg.Wait()
	return ctx.Err()
}

// wait is for when a service failed for a user. sending them more would most likely fail too
type wait struct {
	failures int
	until    time.Time
}

func (q *Queue) run(ctx context.Context, s Scrobbler, kick <-chan struct{}) {
	waits := map[int]wait{}           // by user
	limiter := rate.NewLimiter(2, 10) // ListenBrainz allows 30 requests in 10 seconds
	for ctx.Err() == nil {
		sent, err := q.sendNext(ctx, s, waits)
		if err != nil && ctx.Err() == nil {
			log.Printf("error in %s queue: %v", s.Name(), err)
		}
		if sent {
			_ = limiter.Wait(ctx)
			continue
		}
		select {
		case <-ctx.Done():
		case <-kick:
		case <-time.After(pause(waits, err)):
		}
	}
}

// delay is how long to wait after a number of failures
func delay(failures int) time.Duration {
	return min(maxWait, minWait<<min(failures-1, 10))
}

// pause is how long to do nothing, after there was nothing to do or an error of the database
func pause(waits map[int]wait, err error) time.Duration {
	if err != nil {
		return minWait
	}
	next := maxWait
	for _, w := range waits {
		next = min(next, time.Until(w.until))
	}
	return next
}

// sendNext returns whether there was something to do. it is false after a failure of the database
func (q *Queue) sendNext(ctx context.Context, s Scrobbler, waits map[int]wait) (bool, error) {
	now := time.Now()
	waiting := []int{}
	for userID, w := range waits {
		if now.Before(w.until) {
			waiting = append(waiting, userID)
		}
	}
	waitingList, _ := json.Marshal(waiting)

	// if one can't be sent for some reason of its own, don't let it hold up the others. so it waits by
	// itself too, until the first kick after that, or maxWait. and plays are more important than what is
	// playing
	var id, userID, failures int
	var encoded string
	var stamp, created int64
	var submission bool
	err := q.dbc.DB.DB().QueryRowContext(ctx, `SELECT id, user_id, track, time, submission, created, failures FROM scrobble_queue
		WHERE service=? AND retry<=? AND user_id NOT IN (SELECT value FROM json_each(?))
		ORDER BY failures>0, NOT submission, failures, id LIMIT 1`, s.Name(), now.UnixMilli(), string(waitingList)).
		Scan(&id, &userID, &encoded, &stamp, &submission, &created, &failures)
	if errors.Is(err, sql.ErrNoRows) {
		// nothing left for those whose wait is over
		maps.DeleteFunc(waits, func(_ int, w wait) bool { return !now.Before(w.until) })
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get next: %w", err)
	}
	var track Track
	if err := json.Unmarshal([]byte(encoded), &track); err != nil {
		return false, fmt.Errorf("decode track: %w", err)
	}
	var user db.User
	if err := q.dbc.First(&user, userID).Error; err != nil {
		return false, fmt.Errorf("get user: %w", err)
	}

	var sendErr error
	played := time.UnixMilli(stamp)
	switch {
	case !submission && nowPlayingEnded(track, played, now):
	case now.Sub(time.UnixMilli(created)) > maxAge:
		log.Printf("giving up on telling %s about %q by %q", s.Name(), track.Track, track.Artist)
	case !s.IsUserAuthenticated(user):
		sendErr = errNoAccount
	default:
		sendErr = q.send(ctx, s, user, track, played, submission)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if sendErr == nil || errors.Is(sendErr, ErrRejected) {
			delete(waits, userID) // the service works
		}
	}

	if sendErr != nil && !errors.Is(sendErr, ErrRejected) {
		log.Printf("couldn't tell %s about %q, trying again later: %v", s.Name(), track.Track, sendErr)
		failures++
		userFailures := waits[userID].failures + 1
		now := time.Now()
		waits[userID] = wait{userFailures, now.Add(delay(userFailures))}
		if _, err := q.dbc.DB.DB().ExecContext(ctx, `UPDATE scrobble_queue SET failures=?, retry=? WHERE id=?`,
			failures, now.Add(delay(failures)).UnixMilli(), id); err != nil {
			return false, fmt.Errorf("add failure: %w", err)
		}
		return true, nil
	}
	if sendErr != nil {
		log.Printf("%s doesn't want %q: %v", s.Name(), track.Track, sendErr)
	}
	if _, err := q.dbc.DB.DB().ExecContext(ctx, `DELETE FROM scrobble_queue WHERE id=?`, id); err != nil {
		return false, fmt.Errorf("delete: %w", err)
	}
	return true, nil
}

func (q *Queue) send(ctx context.Context, s Scrobbler, user db.User, track Track, stamp time.Time, submission bool) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return s.Scrobble(ctx, user, track, stamp, submission)
}

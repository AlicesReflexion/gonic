package scrobble

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/deps"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

type service struct {
	name string

	mu   sync.Mutex
	errs map[string]error // by track
	sent []string

	during func() // the request
}

func (s *service) Name() string                          { return s.name }
func (s *service) IsUserAuthenticated(user db.User) bool { return user.LastFMSession != "" }

func (s *service) Scrobble(_ context.Context, user db.User, track Track, stamp time.Time, submission bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.during != nil {
		s.during()
	}
	s.sent = append(s.sent, fmt.Sprintf("%s %s %d %t", user.Name, track.Track, stamp.Unix(), submission))
	return s.errs[track.Track]
}

func (s *service) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	sent := s.sent
	s.sent = nil
	return sent
}

type fixture struct {
	*Queue
	t     *testing.T
	a, b  *service
	users []*db.User
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dbc, err := db.NewMock(deps.DBDriverOptions())
	require.NoError(t, err)
	t.Cleanup(func() { dbc.Close() })
	f := &fixture{t: t, a: &service{name: "a", errs: map[string]error{}}, b: &service{name: "b", errs: map[string]error{}}}
	f.Queue = NewQueue(dbc, []Scrobbler{f.a, f.b})
	for _, name := range []string{"one", "two"} {
		user := &db.User{Name: name, Password: name, LastFMSession: "session"}
		require.NoError(t, dbc.Create(user).Error)
		f.users = append(f.users, user)
	}
	return f
}

func (f *fixture) add(user int, track string, stamp time.Time, submission bool) {
	f.t.Helper()
	tx, err := f.dbc.DB.DB().Begin()
	require.NoError(f.t, err)
	require.NoError(f.t, f.Add(f.t.Context(), tx, f.users[user], Track{Track: track, Duration: 3 * time.Minute}, stamp, submission))
	require.NoError(f.t, tx.Commit())
}

// sendAll sends to service a until there is nothing to do
func (f *fixture) sendAll(waits map[int]wait) []string {
	f.t.Helper()
	for {
		sent, err := f.sendNext(f.t.Context(), f.a, waits)
		require.NoError(f.t, err)
		if !sent {
			return f.a.take()
		}
	}
}

func (f *fixture) queued() (n int) {
	f.t.Helper()
	require.NoError(f.t, f.dbc.DB.DB().QueryRow(`SELECT count(*) FROM scrobble_queue WHERE service='a'`).Scan(&n))
	return n
}

// retry ends the waits of all tracks, but not those of users
func (f *fixture) retry() {
	f.t.Helper()
	_, err := f.dbc.DB.DB().Exec(`UPDATE scrobble_queue SET retry=0`)
	require.NoError(f.t, err)
}

func TestQueueRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.add(0, "before", time.Unix(1000, 0), true)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- f.Run(ctx) }()
	for _, s := range []*service{f.a, f.b} {
		require.Eventually(t, func() bool { return len(s.take()) == 1 }, 5*time.Second, time.Millisecond)
	}
	f.add(1, "after", time.Unix(2000, 0), true)
	f.Kick()
	for _, s := range []*service{f.a, f.b} {
		require.Eventually(t, func() bool { return len(s.take()) == 1 }, 5*time.Second, time.Millisecond)
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestQueueFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	waits := map[int]wait{}
	f.a.errs["bad"] = errors.New("some error")

	// other users aren't affected
	f.add(0, "bad", time.Unix(1, 0), true)
	f.add(0, "good", time.Unix(2, 0), true)
	f.add(1, "good", time.Unix(3, 0), true)
	require.Equal(t, []string{"one bad 1 true", "two good 3 true"}, f.sendAll(waits))
	require.Equal(t, 2, f.queued())
	first := waits[f.users[0].ID]
	require.Equal(t, 1, first.failures)
	require.WithinDuration(t, time.Now().Add(minWait), first.until, 5*time.Second)

	// and next time it is the turn of another track. the bad one waits by itself, and not only for a
	// moment because others go well
	waits[f.users[0].ID] = wait{failures: 5}
	require.Equal(t, []string{"one good 2 true"}, f.sendAll(waits))
	require.Empty(t, waits)
	for _, expected := range []time.Duration{2 * minWait, 4 * minWait} {
		f.retry()
		require.Equal(t, []string{"one bad 1 true"}, f.sendAll(waits))
		require.Equal(t, 1, waits[f.users[0].ID].failures)
		var retry int64
		require.NoError(t, f.dbc.DB.DB().QueryRow(`SELECT retry FROM scrobble_queue WHERE service='a'`).Scan(&retry))
		require.WithinDuration(t, time.Now().Add(expected), time.UnixMilli(retry), 5*time.Second)
		clear(waits)
	}

	f.retry()
	waits[f.users[0].ID] = wait{failures: 50}
	require.Equal(t, []string{"one bad 1 true"}, f.sendAll(waits))
	require.WithinDuration(t, time.Now().Add(maxWait), waits[f.users[0].ID].until, 5*time.Second)

	// too old
	_, err := f.dbc.DB.DB().Exec(`UPDATE scrobble_queue SET created=?`, time.Now().Add(-maxAge-time.Hour).UnixMilli())
	require.NoError(t, err)
	f.retry()
	waits[f.users[0].ID] = wait{failures: 1}
	require.Empty(t, f.sendAll(waits))
	require.Zero(t, f.queued())
}

func TestQueueRejected(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	waits := map[int]wait{}
	f.a.errs["bad"] = fmt.Errorf("invalid: %w", ErrRejected)
	f.add(0, "bad", time.Unix(1, 0), true)
	require.Len(t, f.sendAll(waits), 1)
	require.Empty(t, waits)
	require.Zero(t, f.queued())

	// without a title
	f.add(0, "", time.Unix(1, 0), true)
	require.Zero(t, f.queued())
}

func TestQueueLinkedAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	waits := map[int]wait{}
	link := func(session string) {
		t.Helper()
		require.NoError(t, f.dbc.Model(f.users[0]).Update("last_fm_session", session).Error)
	}
	f.add(0, "first", time.Unix(1, 0), true)
	f.add(0, "second", time.Unix(2, 0), true)
	f.add(1, "other", time.Unix(3, 0), true)

	link("")
	require.Equal(t, []string{"two other 3 true"}, f.sendAll(waits))
	require.Equal(t, 2, f.queued())
	link("new session")
	require.Empty(t, f.sendAll(waits))
	f.retry()
	waits[f.users[0].ID] = wait{failures: 1} // which is over
	require.ElementsMatch(t, []string{"one first 1 true", "one second 2 true"}, f.sendAll(waits))
	require.Zero(t, f.queued())

	// but not forever
	f.add(0, "first", time.Unix(1, 0), true)
	link("")
	_, err := f.dbc.DB.DB().Exec(`UPDATE scrobble_queue SET created=?`, time.Now().Add(-maxAge-time.Hour).UnixMilli())
	require.NoError(t, err)
	require.Empty(t, f.sendAll(waits))
	require.Zero(t, f.queued())
}

func TestQueueNowPlaying(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	now := time.Now()
	f.add(0, "played", time.Unix(1, 0), true)
	f.add(0, "skipped", now, false)
	f.add(0, "ended", now.Add(-time.Hour), false)
	f.add(0, "playing", now, false)
	f.add(1, "skipped", now, false)
	f.add(1, "ended", now.Add(-time.Hour), false)
	require.Equal(t, []string{"one played 1 true", fmt.Sprintf("one playing %d false", now.Unix())}, f.sendAll(map[int]wait{}))

	// the last one doesn't come back when the account is linked again
	f.add(0, "skipped", now, false)
	linked := *f.users[0]
	f.users[0].LastFMSession = ""
	f.add(0, "playing", now, false)
	require.Zero(t, f.queued())
	*f.users[0] = linked

	// it can end while it is in the queue
	f.add(0, "playing", now, false)
	_, err := f.dbc.DB.DB().Exec(`UPDATE scrobble_queue SET time=time-?`, time.Hour.Milliseconds())
	require.NoError(t, err)
	// which says nothing about whether the service works again
	f.a.errs["played"] = errors.New("down")
	f.add(0, "played", time.Unix(1, 0), true)
	_, err = f.dbc.DB.DB().Exec(`UPDATE scrobble_queue SET failures=1 WHERE submission`) // so it goes after that
	require.NoError(t, err)
	waits := map[int]wait{f.users[0].ID: {failures: 5}}
	require.Equal(t, []string{"one played 1 true"}, f.sendAll(waits))
	require.Equal(t, 6, waits[f.users[0].ID].failures)
	require.Equal(t, 1, f.queued())
}

// a service that only takes plays still gets them, no matter how often another track starts
func TestQueueNowPlayingFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	now := time.Now()
	waits := map[int]wait{}
	f.a.errs["playing"], f.a.errs["played"] = errors.New("not supported"), errors.New("down")
	playing := fmt.Sprintf("one playing %d false", now.Unix())
	f.add(0, "played", time.Unix(1, 0), true)
	require.Equal(t, []string{"one played 1 true"}, f.sendAll(waits))

	next := func() []string {
		t.Helper()
		f.retry()
		waits[f.users[0].ID] = wait{failures: 1}
		return f.sendAll(waits)
	}
	f.add(0, "playing", now, false)
	require.Equal(t, []string{playing}, next()) // had no turn yet
	f.a.errs["played"] = nil
	require.Equal(t, []string{"one played 1 true", playing}, next())
	f.add(0, "playing", now, false)
	f.add(0, "played", time.Unix(2, 0), true)
	require.Equal(t, []string{"one played 2 true", playing}, next())
}

func TestQueueReplacedWhileSending(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	now := time.Now()
	f.add(0, "first", now, false)
	f.a.during = func() {
		f.a.during = nil
		f.add(0, "second", now, false)
	}
	sent, err := f.sendNext(t.Context(), f.a, map[int]wait{})
	require.NoError(t, err)
	require.True(t, sent)
	require.Equal(t, 1, f.queued())
	require.Len(t, f.sendAll(map[int]wait{}), 2)
}

func TestNowPlayingEnded(t *testing.T) {
	t.Parallel()
	now := time.Now()
	started := now.Add(-50 * time.Second)
	require.True(t, nowPlayingEnded(Track{Duration: 20 * time.Second}, started, now))
	require.False(t, nowPlayingEnded(Track{Duration: 2 * time.Minute}, started, now))
	require.False(t, nowPlayingEnded(Track{}, started, now))
	require.True(t, nowPlayingEnded(Track{}, started.Add(-time.Minute), now))
}

func TestQueuePause(t *testing.T) {
	t.Parallel()
	over, waiting := wait{until: time.Now().Add(-time.Hour)}, wait{until: time.Now().Add(time.Minute)}
	require.Equal(t, maxWait, pause(nil, nil))
	require.LessOrEqual(t, pause(map[int]wait{1: over, 2: waiting}, nil), time.Duration(0))
	require.InDelta(t, time.Minute, pause(map[int]wait{2: waiting}, nil), float64(5*time.Second))
	// not at once after an error, which most likely left the wait as it is
	require.Equal(t, minWait, pause(map[int]wait{1: over}, errors.New("database error")))
}

// nothing is left to send to the user once their wait is over
func TestQueueForgetsWaits(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	waits := map[int]wait{f.users[0].ID: {failures: 1}, f.users[1].ID: {failures: 1, until: time.Now().Add(time.Hour)}}
	require.Empty(t, f.sendAll(waits))
	require.Len(t, waits, 1)
}

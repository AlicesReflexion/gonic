// Package relations finds out which songs sample, cover or remix each other, and so on. It asks the
// Last.fm shim about every song, which knows it from MusicBrainz and Genius.
//
// The two are asked independently of each other, as MusicBrainz is done after some hours, but Genius
// only answers so many requests a day. That takes it more than a week for a big library. Everything
// is stored in the database, so it goes on where it was after a restart.
package relations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/lastfm"
)

const (
	MusicBrainz = "musicbrainz"
	Genius      = "genius"
)

const (
	requestTimeout = 2 * time.Minute // it can take the shim a while when MusicBrainz is busy

	// how long a song waits after its lookup failed. doubles with each failure
	minRetry = 10 * time.Minute
	maxRetry = 24 * time.Hour

	// after this many failures in a row it's not about the song, so the source gets a pause
	maxFailures = 3
	minPause    = time.Minute

	batchSize    = 100
	idlePause    = time.Minute // until it looks for new songs again
	scanPause    = 5 * time.Second
	dbErrorPause = 30 * time.Second
)

var errNoAnswer = errors.New("no answer")

// Asker is a lastfm.Client
type Asker interface {
	TrackGetRelations(ctx context.Context, source, artistName, trackName, mbid, albumMBID string) (lastfm.Relations, error)
}

// Finder asks about all songs once it was started, and then about those that are new
type Finder struct {
	dbc        *db.DB
	db         *sql.DB
	asker      Asker
	isScanning func() bool
	sources    []*source
	unlinked   atomic.Bool // there can be answers that updateLinks hasn't seen
	answers    atomic.Int64
	linkedScan string // time of the last scan that updateLinks has seen
}

func New(dbc *db.DB, asker Asker, isScanning func() bool) *Finder {
	f := &Finder{dbc: dbc, db: dbc.DB.DB(), asker: asker, isScanning: isScanning}
	f.unlinked.Store(true)
	for _, name := range []string{MusicBrainz, Genius} {
		f.sources = append(f.sources, &source{Finder: f, name: name, kick: make(chan struct{}, 1)})
	}
	return f
}

// Start has Run ask about all songs. this is remembered, so once is enough
func (f *Finder) Start() error {
	if err := f.dbc.SetSetting(db.SongRelations, "1"); err != nil {
		return fmt.Errorf("set setting: %w", err)
	}
	for _, s := range f.sources {
		select {
		case s.kick <- struct{}{}:
		default:
		}
	}
	return nil
}

func (f *Finder) IsStarted() (bool, error) {
	setting, err := f.dbc.GetSetting(db.SongRelations)
	return setting != "", err
}

// Answers goes up with each answer since the start, so others can tell when there are new ones
func (f *Finder) Answers() int64 {
	return f.answers.Load()
}

// Run asks about songs until ctx is done
func (f *Finder) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	for _, s := range f.sources {
		wg.Go(func() { s.run(ctx) })
	}
	wg.Go(func() { f.runLinks(ctx) })
	wg.Wait()
	return ctx.Err()
}

type source struct {
	*Finder
	name     string
	kick     chan struct{}
	asking   atomic.Bool // false if there is nothing to do for a while
	failures int         // in a row

	pausedUntil atomic.Pointer[time.Time] // after failures
}

func (s *source) run(ctx context.Context) {
	for ctx.Err() == nil {
		pause, err := s.askSome(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("error looking for song relations on %s: %v", s.name, err)
			pause = dbErrorPause
		}
		select {
		case <-ctx.Done():
		case <-s.kick:
		case <-time.After(pause):
		}
	}
}

// askSome asks about the next songs, and returns how long to wait before calling it again. an error
// is one of the database
func (s *source) askSome(ctx context.Context) (time.Duration, error) {
	if started, err := s.IsStarted(); err != nil || !started {
		return idlePause, err
	}
	songs, err := s.nextSongs(ctx, time.Now())
	if err != nil {
		return 0, fmt.Errorf("get next songs: %w", err)
	}
	s.asking.Store(len(songs) > 0)
	if len(songs) == 0 {
		return idlePause, nil
	}
	var failedAlbum string
	for _, song := range songs {
		// a scan has more important things to write
		if s.isScanning() {
			return scanPause, nil
		}
		// MusicBrainz is asked about the whole album, so the rest of it would fail too. they are still
		// due the next time
		if s.name == MusicBrainz && song.albumMBID != "" && song.albumMBID == failedAlbum {
			continue
		}
		failures := s.failures
		pause, err := s.askAbout(ctx, song)
		if err != nil || pause > 0 {
			s.asking.Store(pause < linkInterval)
			return pause, err
		}
		if s.failures > failures {
			failedAlbum = song.albumMBID
		}
	}
	return 0, nil
}

type song struct {
	id                             int
	artist, title, mbid, albumMBID string
	failures                       int
}

// nextSongs returns songs that are due. those that failed before come first, as there are few of
// them. then the newest albums, so that new music doesn't have to wait for all of the old. songs of
// one album follow each other, because MusicBrainz answers for all of them at once
func (s *source) nextSongs(ctx context.Context, now time.Time) ([]song, error) {
	if s.name == MusicBrainz {
		// package classical waits for these, and they are few
		if songs, err := s.nextSongsOf(ctx, now, `album_id IN (`+db.ClassicalAlbums+`)`); len(songs) > 0 || err != nil {
			return songs, err
		}
	}
	return s.nextSongsOf(ctx, now, `true`)
}

func (s *source) nextSongsOf(ctx context.Context, now time.Time, where string) ([]song, error) {
	res, err := s.db.QueryContext(ctx, `
		WITH due AS (
			SELECT * FROM (SELECT track_id, failures, 0 AS new FROM song_lookups JOIN tracks ON tracks.id=track_id
				WHERE source=?1 AND retry<=?2 AND `+where+` ORDER BY retry LIMIT ?3)
			UNION ALL
			SELECT * FROM (SELECT id, 0, 1 FROM tracks
				WHERE NOT EXISTS (SELECT 1 FROM song_lookups WHERE source=?1 AND track_id=tracks.id) AND `+where+`
				ORDER BY album_id DESC, id LIMIT ?3)
		)
		SELECT tracks.id, coalesce(tag_track_artist, ''), coalesce(tracks.tag_title, ''), coalesce(tracks.tag_brainz_id, ''),
			coalesce(albums.tag_brainz_id, ''), failures
		FROM due JOIN tracks ON tracks.id=track_id JOIN albums ON albums.id=album_id
		ORDER BY new, album_id DESC, tracks.id LIMIT ?3`, s.name, now.UnixMilli(), batchSize)
	if err != nil {
		return nil, err
	}
	defer res.Close()
	var ret []song
	for res.Next() {
		var song song
		if err := res.Scan(&song.id, &song.artist, &song.title, &song.mbid, &song.albumMBID, &song.failures); err != nil {
			return nil, err
		}
		ret = append(ret, song)
	}
	return ret, res.Err()
}

// askAbout asks about a song and stores the answer. it returns how long to leave the source alone
func (s *source) askAbout(ctx context.Context, song song) (time.Duration, error) {
	var answer lastfm.Relations
	status, retryAfter := "unknown", time.Duration(0)
	var err error
	if song.artist != "" && song.title != "" {
		answer, status, retryAfter, err = s.ask(ctx, song)
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err == nil {
		s.failures = 0
		return 0, s.store(ctx, song, answer, status)
	}

	s.failures++
	song.failures++
	retry := max(retryAfter, min(maxRetry, minRetry<<min(song.failures-1, 10)))
	if _, err := s.db.ExecContext(ctx, `INSERT INTO song_lookups (source, track_id, status, failures, retry) VALUES (?, ?, 'failed', ?, ?)
		ON CONFLICT DO UPDATE SET status=excluded.status, failures=excluded.failures, retry=excluded.retry`,
		s.name, song.id, song.failures, time.Now().Add(retry).UnixMilli()); err != nil {
		return 0, fmt.Errorf("store failure: %w", err)
	}
	if s.failures < maxFailures {
		return 0, nil
	}
	pause := max(retryAfter, minPause)
	until := time.Now().Add(pause)
	s.pausedUntil.Store(&until)
	log.Printf("couldn't get song relations from %s, trying again in %s: %v", s.name, pause, err)
	return pause, nil
}

// ask returns what the source says about a song, and its status. with an error, it may return how long
// to wait
func (s *source) ask(ctx context.Context, song song) (lastfm.Relations, string, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	answer, err := s.asker.TrackGetRelations(ctx, s.name, song.artist, song.title, song.mbid, song.albumMBID)
	if err != nil {
		return answer, "", 0, err
	}
	i := slices.IndexFunc(answer.Sources, func(a lastfm.RelationSource) bool { return a.Name == s.name })
	if i < 0 {
		return answer, "", 0, errNoAnswer
	}
	switch a := answer.Sources[i]; a.Status {
	case "ok", "unknown":
		return answer, a.Status, 0, nil
	default:
		return answer, "", time.Duration(a.RetryAfter) * time.Second, fmt.Errorf("%w: status %q", errNoAnswer, a.Status)
	}
}

// store replaces the last answer
func (s *source) store(ctx context.Context, song song, answer lastfm.Relations, status string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// a scan can have changed the tags since nextSongs, or removed the song. then the answer isn't
	// about it anymore, and it is still due
	var unchanged bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tracks WHERE id=?
		AND (coalesce(tag_track_artist, ''), coalesce(tag_title, ''), coalesce(tag_brainz_id, ''))=(?, ?, ?))`,
		song.id, song.artist, song.title, song.mbid).Scan(&unchanged); err != nil {
		return fmt.Errorf("check tags: %w", err)
	}
	if !unchanged {
		return nil
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO song_lookups (source, track_id, status) VALUES (?, ?, ?)
		ON CONFLICT DO UPDATE SET status=excluded.status, failures=0, retry=NULL`, s.name, song.id, status); err != nil {
		return fmt.Errorf("store lookup: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM song_relations WHERE track_id=? AND source=?`, song.id, s.name); err != nil {
		return fmt.Errorf("delete old relations: %w", err)
	}
	for _, r := range answer.Relations {
		if _, err := tx.ExecContext(ctx, `INSERT INTO song_relations (track_id, source, type, name, artist, mbid, work) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			song.id, s.name, r.Type, r.Name, r.Artist, r.MBID, r.Work); err != nil {
			return fmt.Errorf("store relation: %w", err)
		}
	}
	if s.name == MusicBrainz { // Genius doesn't know works
		if _, err := tx.ExecContext(ctx, `DELETE FROM song_works WHERE track_id=?`, song.id); err != nil {
			return fmt.Errorf("delete old works: %w", err)
		}
		for _, w := range answer.Works {
			if _, err := tx.ExecContext(ctx, `INSERT INTO song_works (track_id, mbid, name, cover) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`,
				song.id, w.MBID, w.Name, w.Cover); err != nil {
				return fmt.Errorf("store work: %w", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	s.unlinked.Store(true)
	if s.name == MusicBrainz {
		s.answers.Add(1)
	}
	return nil
}

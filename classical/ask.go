package classical

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"go.senan.xyz/gonic/lastfm"
)

// what the shim says about a question
const (
	statusOK      = "ok"
	statusUnknown = "unknown"
	statusWorking = "working"
	statusFailed  = "failed"

	statusAgain = "again" // a work whose composer wasn't known the first time
)

var errNoAnswer = errors.New("no answer")

type dueQuestion struct {
	question
	status   string
	failures int
	answer   string
}

// next returns what to ask, or nil if nothing is due
func (f *Finder) next(ctx context.Context, now time.Time) (*dueQuestion, error) {
	var q dueQuestion
	// what was never answered comes before what is only asked again. then the newest albums
	err := f.db.QueryRowContext(ctx, `SELECT kind, mbid, status, failures, answer FROM classical_lookups
		WHERE retry<=?1 AND (kind<>?2 OR status=?3 OR (SELECT count(*) FROM classical_lookups WHERE status=?3)<?4)
		ORDER BY status IN (?5, ?6), album DESC, kind<>?7, kind<>?2, kind<>?8, mbid LIMIT 1`,
		now.UnixMilli(), askCatalogue, statusWorking, maxLoading, statusOK, statusUnknown, askComposer, askWork).
		Scan(&q.kind, &q.mbid, &q.status, &q.failures, &q.answer)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &q, err
}

// ask asks a question, and stores the answer
func (f *Finder) ask(ctx context.Context, q dueQuestion) error {
	a, err := f.askShim(ctx, q)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return f.storeFailure(ctx, q, a.retry, err)
	}
	if a.status == statusWorking {
		f.failures = 0
		return f.storeLookup(ctx, q, statusWorking, q.answer, a.retry)
	}
	if a.store != nil {
		if err := a.store(); err != nil {
			return fmt.Errorf("store answer about %s %s: %w", q.kind, q.mbid, err)
		}
	}
	f.failures = 0
	if q.kind != askRelease && q.kind != askIncipits { // nothing else depends on these
		f.outdated.Store(true)
	}
	return f.storeLookup(ctx, q, a.status, a.answer, a.retry)
}

func (f *Finder) storeLookup(ctx context.Context, q dueQuestion, status, answer string, retry time.Duration) error {
	if _, err := f.db.ExecContext(ctx, `UPDATE classical_lookups SET status=?, failures=0, answer=?, retry=? WHERE kind=? AND mbid=?`,
		status, answer, time.Now().Add(retry).UnixMilli(), q.kind, q.mbid); err != nil {
		return fmt.Errorf("store lookup: %w", err)
	}
	return nil
}

func (f *Finder) storeFailure(ctx context.Context, q dueQuestion, retryAfter time.Duration, reason error) error {
	retry := max(retryAfter, min(maxRetry, minRetry<<min(q.failures, 10)))
	if _, err := f.db.ExecContext(ctx, `UPDATE classical_lookups SET status=?, failures=failures+1, retry=? WHERE kind=? AND mbid=?`,
		statusFailed, time.Now().Add(retry).UnixMilli(), q.kind, q.mbid); err != nil {
		return fmt.Errorf("store failure: %w", err)
	}
	f.failures++
	if f.failures >= maxFailures {
		until := time.Now().Add(failurePause)
		f.pausedUntil.Store(&until)
		log.Printf("couldn't find out about classical music, trying again in %s: %v", failurePause, reason)
	}
	return nil
}

// answer is what the shim said
type answer struct {
	status string
	answer string        // for classical_lookups
	retry  time.Duration // until the question should be asked again
	store  func() error  // can be nil
}

// askShim returns an error if there is no answer. then only retry can be set
func (f *Finder) askShim(ctx context.Context, q dueQuestion) (answer, error) {
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	switch q.kind {
	case askComposer:
		info, err := f.asker.ComposerGetInfo(reqCtx, q.mbid)
		a, err := checkLookup(info.Lookup, otherAge, err)
		if a.status == statusOK {
			a.answer = info.MBID
			a.store = func() error { return f.storeComposer(ctx, info) }
		}
		return a, err

	case askCatalogue:
		return f.askCatalogue(reqCtx, ctx, q)

	case askIncipits:
		return f.askIncipits(reqCtx, ctx, q)

	case askWork:
		info, err := f.asker.WorkGetInfo(reqCtx, q.mbid)
		a, err := checkLookup(info.Lookup, otherAge, err)
		if a.status == statusOK && info.Composer.MBID == "" {
			var original answer
			if info.Composer, original, err = f.composerOfOriginal(reqCtx, info.Works); err != nil {
				return original, err
			}
		}
		if a.status == statusOK {
			a.answer = info.Composer.MBID
			a.store = func() error { return f.storeWorkInfo(ctx, q.mbid, info) }
			if q.status == statusAgain {
				a.status = statusUnknown // in case it still can't be stored, so that it isn't asked for ever
			}
		}
		return a, err

	default:
		performers, err := f.asker.AlbumGetPerformers(reqCtx, q.mbid)
		a, err := checkLookup(performers.Lookup, otherAge, err)
		if a.status == statusOK {
			a.store = func() error { return f.storePerformers(ctx, q.mbid, performers.Recordings) }
		}
		return a, err
	}
}

// composerOfOriginal is for arrangements that MusicBrainz names no composer for
func (f *Finder) composerOfOriginal(ctx context.Context, works []lastfm.Composition) (lastfm.Composer, answer, error) {
	for _, w := range works {
		if w.VariantOf == "" {
			continue
		}
		original, err := f.asker.WorkGetInfo(ctx, w.VariantOf)
		a, err := checkLookup(original.Lookup, 0, err)
		return original.Composer, a, err
	}
	return lastfm.Composer{}, answer{}, nil
}

func checkLookup(l lastfm.Lookup, age time.Duration, err error) (answer, error) {
	if err != nil {
		return answer{}, err
	}
	retry := time.Duration(l.RetryAfter) * time.Second
	switch l.Status {
	case statusOK, statusUnknown:
		if l.Incomplete != "" {
			age = incompleteAge
		}
		return answer{status: l.Status, retry: age}, nil
	case statusWorking:
		return answer{status: l.Status, retry: max(retry, time.Second)}, nil
	default:
		return answer{retry: retry}, fmt.Errorf("%w: status %q", errNoAnswer, l.Status)
	}
}

// askCatalogue gets all pages
func (f *Finder) askCatalogue(reqCtx, ctx context.Context, q dueQuestion) (answer, error) {
	first, err := f.asker.ComposerGetWorks(reqCtx, q.mbid, 1)
	a, err := checkLookup(first.Lookup, catalogueAge, err)
	if err != nil || a.status != statusOK {
		return a, err
	}
	// an old answer, while the shim gets a new one
	a.answer = fmt.Sprint(first.Updated)
	if a.answer == q.answer && first.Incomplete == "" {
		a.retry = staleRetry
		return a, nil
	}
	if first.Incomplete == "" {
		a.retry = max(staleRetry, time.Until(time.Unix(first.Updated, 0).Add(catalogueAge)))
	}
	works := first.Works
	for page := 2; page <= first.TotalPages; page++ {
		next, err := f.asker.ComposerGetWorks(reqCtx, q.mbid, page)
		if next, err := checkLookup(next.Lookup, 0, err); err != nil {
			return next, err
		}
		if next.Updated != first.Updated {
			return answer{}, fmt.Errorf("%w: the works changed between pages", errNoAnswer)
		}
		works = append(works, next.Works...)
	}
	a.store = func() error {
		id, err := f.composerID(ctx, q.mbid)
		if err != nil || id == 0 {
			return err
		}
		return f.storeCatalogue(ctx, id, first.Composer, works)
	}
	return a, nil
}

// askIncipits gets the opening bars of all works that are stored of a composer
func (f *Finder) askIncipits(reqCtx, ctx context.Context, q dueQuestion) (answer, error) {
	a := answer{status: statusOK, answer: q.answer, retry: incipitsAge}
	ids, mbids, err := f.worksOf(ctx, q.mbid)
	if err != nil {
		return a, err
	}
	var incipits []lastfm.Incipit
	for some := range slices.Chunk(mbids, lastfm.MaxIncipits) {
		next, err := f.asker.WorkGetIncipits(reqCtx, some)
		if err != nil {
			return answer{}, err
		}
		if incipits == nil {
			if a.answer = fmt.Sprint(next.Updated); a.answer == q.answer {
				return a, nil
			}
		}
		incipits = append(incipits, next.Incipits...)
	}
	a.store = func() error { return f.storeIncipits(ctx, ids, incipits) }
	return a, nil
}

func (f *Finder) storeComposer(ctx context.Context, c lastfm.ComposerInfo) error {
	_, err := f.db.ExecContext(ctx, `INSERT INTO composers (mbid, name, sort_name, born, died, verdict) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (mbid) DO UPDATE SET sort_name=excluded.sort_name, verdict=excluded.verdict`,
		c.MBID, c.Name, c.SortName, c.Born, c.Died, cmp.Or(c.Classical, unsure))
	return err
}

// storeWorkInfo stores a work that isn't in a catalogue. if nothing is known about the composer yet, the
// question is asked again once there is
func (f *Finder) storeWorkInfo(ctx context.Context, mbid string, info lastfm.Compositions) error {
	// MusicBrainz merged it with another one since the song was looked up
	if info.Current != mbid {
		if _, err := f.db.ExecContext(ctx, `UPDATE OR REPLACE song_works SET mbid=? WHERE mbid=?`, info.Current, mbid); err != nil {
			return fmt.Errorf("replace old mbid: %w", err)
		}
	}
	id, err := f.composerID(ctx, info.Composer.MBID)
	if err != nil || id == 0 {
		return err
	}
	return f.storeLine(ctx, id, info.Works)
}

// composerID returns 0 if it isn't one of classical music
func (f *Finder) composerID(ctx context.Context, mbid string) (int, error) {
	var id int
	err := f.db.QueryRowContext(ctx, `SELECT id FROM composers WHERE mbid=? AND classical`, mbid).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

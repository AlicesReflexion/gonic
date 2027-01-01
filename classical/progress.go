package classical

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"go.senan.xyz/gonic/db"
)

// Progress is for the admin page
type Progress struct {
	Started bool // the song relations are, which this needs

	Asked, Questions int
	Failed           int
	Loading          []string // whose works the shim is loading
	PausedUntil      time.Time

	Composers, Unsure int
	Pieces, Songs     int // in the library
}

func (f *Finder) Progress(ctx context.Context) (Progress, error) {
	var p Progress
	var err error
	if p.Started, err = f.relations.IsStarted(); err != nil || !p.Started {
		return p, err
	}
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE status IN (?, ?)), count(*), count(*) FILTER (WHERE status=?) FROM classical_lookups`,
		statusOK, statusUnknown, statusFailed).Scan(&p.Asked, &p.Questions, &p.Failed); err != nil {
		return Progress{}, fmt.Errorf("count questions: %w", err)
	}
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE classical), count(*) FILTER (WHERE `+isUnsure+`) FROM composers`).Scan(&p.Composers, &p.Unsure); err != nil {
		return Progress{}, fmt.Errorf("count composers: %w", err)
	}
	if err := f.db.QueryRowContext(ctx, `SELECT count(DISTINCT piece_id), count(DISTINCT track_id) FROM song_works JOIN works USING (mbid)`).Scan(&p.Pieces, &p.Songs); err != nil {
		return Progress{}, fmt.Errorf("count pieces: %w", err)
	}
	res, err := f.db.QueryContext(ctx, `SELECT name FROM composers JOIN classical_lookups USING (mbid) WHERE kind=? AND status=? ORDER BY album DESC`, askCatalogue, statusWorking)
	if err != nil {
		return Progress{}, fmt.Errorf("get loading composers: %w", err)
	}
	defer res.Close()
	for res.Next() {
		var name string
		if err := res.Scan(&name); err != nil {
			return Progress{}, fmt.Errorf("scan loading composers: %w", err)
		}
		p.Loading = append(p.Loading, name)
	}
	if until := f.pausedUntil.Load(); until != nil && time.Now().Before(*until) {
		p.PausedUntil = until.Round(0) // without the monotonic clock, which would be shown
	}
	return p, res.Err()
}

// isUnsure is for composers an admin should decide about
const isUnsure = `verdict='` + unsure + `' AND manual IS NULL`

// Composer is someone whom the shim was asked about
type Composer struct {
	ID         int
	Name       string
	Born, Died string // years
	Songs      int
	Unsure     bool // an admin should decide
	Classical  bool
	Manual     sql.NullBool // what an admin said
}

// Composers returns everyone by name
func (f *Finder) Composers(ctx context.Context) ([]*Composer, error) {
	res, err := f.db.QueryContext(ctx, `SELECT id, name, substr(born, 1, 4), substr(died, 1, 4),
			(SELECT count(DISTINCT track_id) FROM composer_artists JOIN track_credits USING (artist_id) WHERE composer_id=composers.id AND role=?),
			`+isUnsure+`, classical, manual
		FROM composers ORDER BY coalesce(nullif(sort_name, ''), name) COLLATE NOCASE`, db.RoleComposer)
	if err != nil {
		return nil, fmt.Errorf("get composers: %w", err)
	}
	defer res.Close()
	var ret []*Composer
	for res.Next() {
		var c Composer
		if err := res.Scan(&c.ID, &c.Name, &c.Born, &c.Died, &c.Songs, &c.Unsure, &c.Classical, &c.Manual); err != nil {
			return nil, fmt.Errorf("scan composer: %w", err)
		}
		ret = append(ret, &c)
	}
	return ret, res.Err()
}

// SetManual stores whether a composer is one of classical music according to an admin. nil leaves it to the
// shim and the library again
func (f *Finder) SetManual(ctx context.Context, composerID int, classical *bool) error {
	if _, err := f.db.ExecContext(ctx, `UPDATE composers SET manual=? WHERE id=?`, classical, composerID); err != nil {
		return fmt.Errorf("update composer: %w", err)
	}
	return f.replan(ctx)
}

// AddComposer is for someone that the shim wasn't asked about, as nothing looked like classical music. it
// returns whether there is such an artist
func (f *Finder) AddComposer(ctx context.Context, name string) (bool, error) {
	res, err := f.db.ExecContext(ctx, `INSERT INTO composers (mbid, name, sort_name, born, died, verdict, manual)
		SELECT music_brainz_id, name, '', '', '', ?, true FROM artists WHERE name=? COLLATE NOCASE AND music_brainz_id<>''
			AND EXISTS (SELECT 1 FROM track_credits WHERE artist_id=artists.id AND role=?)
		ON CONFLICT (mbid) DO UPDATE SET manual=true`, unsure, name, db.RoleComposer)
	if err != nil {
		return false, fmt.Errorf("add composer: %w", err)
	}
	if n, err := res.RowsAffected(); n == 0 || err != nil {
		return false, err
	}
	return true, f.replan(ctx)
}

func (f *Finder) replan(ctx context.Context) error {
	if err := f.plan(ctx); err != nil {
		return fmt.Errorf("plan: %w", err)
	}
	select {
	case f.kick <- struct{}{}:
	default:
	}
	return nil
}

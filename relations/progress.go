package relations

import (
	"context"
	"fmt"
	"time"
)

// Progress says how far Run is
type Progress struct {
	Started bool
	Songs   int
	Links   int // between songs of the library
	Sources []SourceProgress
}

type SourceProgress struct {
	Name        string
	Done        int
	Failed      int       // they are asked about again later
	PausedUntil time.Time // zero if it isn't paused
	Limited     bool      // the source said to wait for longer, as Genius does once it had enough requests for a day
}

func (f *Finder) Progress(ctx context.Context) (Progress, error) {
	started, err := f.IsStarted()
	if err != nil || !started {
		return Progress{}, err
	}
	p := Progress{Started: true}
	if err := f.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM tracks), (SELECT count(*) FROM song_links)`).Scan(&p.Songs, &p.Links); err != nil {
		return Progress{}, fmt.Errorf("count songs: %w", err)
	}
	for _, s := range f.sources {
		sp := SourceProgress{Name: s.name}
		if err := f.db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE retry IS NULL), count(*) FILTER (WHERE failures>0)
			FROM song_lookups WHERE source=?`, s.name).Scan(&sp.Done, &sp.Failed); err != nil {
			return Progress{}, fmt.Errorf("count lookups: %w", err)
		}
		if until := s.pausedUntil.Load(); until != nil && time.Now().Before(*until) {
			sp.PausedUntil = until.Round(0) // without the monotonic clock, which would be shown
			sp.Limited = time.Until(*until) > minPause
		}
		p.Sources = append(p.Sources, sp)
	}
	return p, nil
}

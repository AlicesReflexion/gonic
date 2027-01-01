package classical

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"go.senan.xyz/gonic/lastfm"
)

// inTx starts with a write, as a transaction that starts with a read fails if someone else writes before it does
func (f *Finder) inTx(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, `UPDATE classical_lookups SET retry=retry WHERE kind=''`); err != nil {
		return fmt.Errorf("lock: %w", err)
	}
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// each scans one row after the other into dest
func each(ctx context.Context, tx *sql.Tx, query string, args, dest []any, do func()) error {
	res, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer res.Close()
	for res.Next() {
		if err := res.Scan(dest...); err != nil {
			return err
		}
		do()
	}
	return res.Err()
}

// workColumns are what the shim says about a work, and whether it isn't in the catalogue of its composer
//
//nolint:gochecknoglobals
var workColumns = []string{
	"extra", "mbid", "kind", "parent", "position", "variant", "variant_of", "listed",
	"name", "note", "english", "part", "numeral", "number", "set_name", "key", "nickname", "tempo",
	"opus", "catalogue", "numbers", "form", "type", "scoring",
	"begin_year", "end_year", "published", "premiered",
	"status", "arrangers", "cocomposers", "sources",
}

func workValues(w *work) []any {
	return []any{
		w.extra, w.MBID, w.Kind, w.Parent, orNull(w.Position), w.Variant, w.VariantOf, w.Listed,
		w.Name, w.Note, w.English, w.Part, w.Numeral, orNull(toNumber(w.Number)), w.Set, w.Key, w.Nickname, w.Tempo,
		w.Opus, w.Catalogue, toJSON(numbers(&w.Composition)), w.Form, w.Type, toJSON(w.Scoring),
		orNull(w.Begin), orNull(w.End), orNull(w.Published), orNull(w.Premiered),
		toJSON(w.Status), toJSON(people(w.Arrangers)), toJSON(people(w.CoComposers)), toJSON(w.Sources),
	}
}

// numbers are pairs of a catalogue and the number in there
func numbers(w *lastfm.Composition) [][2]string {
	var ret [][2]string
	for _, n := range w.Numbers {
		ret = append(ret, [2]string{n.Catalogue, n.Number})
	}
	return ret
}

func people(list []lastfm.Named) []string {
	var ret []string
	for _, p := range list {
		ret = append(ret, p.Name)
	}
	return ret
}

func toJSON(v any) string {
	data, _ := json.Marshal(v)
	if string(data) == "null" {
		return "[]"
	}
	return string(data)
}

func orNull(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

// prepareStoreWork is for storeWork, as a catalogue can have thousands of works
func prepareStoreWork(ctx context.Context, tx *sql.Tx) (*sql.Stmt, error) {
	columns := strings.Join(workColumns, ", ")
	marks := strings.Repeat(", ?", len(workColumns))
	return tx.PrepareContext(ctx, fmt.Sprintf(`INSERT INTO works (composer_id, %[1]s) VALUES (?%[2]s)
		ON CONFLICT (mbid) DO UPDATE SET (%[1]s)=(excluded.%[3]s)
		WHERE works.composer_id=excluded.composer_id AND (works.%[4]s) IS NOT (excluded.%[3]s)`,
		columns, marks, strings.Join(workColumns, ", excluded."), strings.Join(workColumns, ", works.")))
}

// storeWork adds a work, or updates it if something about it is different. a work that another composer has too
// stays with the first one
func storeWork(ctx context.Context, prepared *sql.Stmt, composerID int, w *work) error {
	_, err := prepared.ExecContext(ctx, append([]any{composerID}, workValues(w)...)...)
	return err
}

// storeCatalogue replaces the works of a composer. only those are stored that someone can see: what is on the
// composer's list, what songs in the library perform, and everything that is needed for these
func (f *Finder) storeCatalogue(ctx context.Context, composerID int, composer lastfm.Composer, works []lastfm.Composition) error {
	return f.changeWorks(ctx, composerID, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE composers SET (name, born, died, begin_year, end_year, periods)=(?1, ?2, ?3, ?4, ?5, ?6)
			WHERE id=?7 AND (name, born, died, begin_year, end_year, periods) IS NOT (?1, ?2, ?3, ?4, ?5, ?6)`,
			composer.Name, composer.Born, composer.Died, orNull(composer.Begin), orNull(composer.End), toJSON(composer.Periods), composerID); err != nil {
			return fmt.Errorf("update composer: %w", err)
		}
		performed := map[string]bool{}
		var mbid string
		if err := each(ctx, tx, `SELECT mbid FROM song_works UNION SELECT variant_of FROM works WHERE composer_id<>?`, []any{composerID}, []any{&mbid}, func() { performed[mbid] = true }); err != nil {
			return fmt.Errorf("get performed works: %w", err)
		}
		old := map[string]*work{}
		if err := eachWork(ctx, tx, composerID, func(w *work) { old[w.MBID] = w }); err != nil {
			return fmt.Errorf("get old works: %w", err)
		}

		all := map[string]*work{}
		for mbid, w := range old {
			if w.extra {
				all[mbid] = w
			}
		}
		for i := range works {
			all[works[i].MBID] = &work{Composition: works[i]}
		}
		keep := needed(works, all, performed)
		prepared, err := prepareStoreWork(ctx, tx)
		if err != nil {
			return fmt.Errorf("prepare: %w", err)
		}
		defer prepared.Close()
		for i := range works {
			if w := &works[i]; keep[w.MBID] {
				if err := storeWork(ctx, prepared, composerID, &work{Composition: *w}); err != nil {
					return fmt.Errorf("store work: %w", err)
				}
			}
		}
		for mbid, w := range old {
			if !keep[mbid] {
				if _, err := tx.ExecContext(ctx, `DELETE FROM works WHERE id=?`, w.id); err != nil {
					return fmt.Errorf("delete work: %w", err)
				}
			}
		}
		return nil
	})
}

// needed returns which works to keep. all has more than the catalogue
func needed(catalogue []lastfm.Composition, all map[string]*work, performed map[string]bool) map[string]bool {
	get := resolver(func(mbid string) *work { return all[mbid] })
	keep := map[string]bool{}
	var add func(w *work)
	add = func(w *work) {
		if w != nil && !keep[w.MBID] {
			keep[w.MBID] = true
			add(get(w.Parent))
			add(get(w.VariantOf))
		}
	}
	for mbid, w := range all {
		if w.Listed || performed[mbid] {
			add(w)
		}
	}
	// and all movements of these pieces
	pieces := maps.Clone(keep)
	for i := range catalogue {
		if line := get.line(all[catalogue[i].MBID]); pieces[line[len(line)-1].MBID] {
			keep[catalogue[i].MBID] = true
		}
	}
	return keep
}

// storeLine adds a work that is not in the catalogue of its composer, with everything it is a part of
func (f *Finder) storeLine(ctx context.Context, composerID int, works []lastfm.Composition) error {
	return f.changeWorks(ctx, composerID, func(tx *sql.Tx) error {
		prepared, err := prepareStoreWork(ctx, tx)
		if err != nil {
			return fmt.Errorf("prepare: %w", err)
		}
		defer prepared.Close()
		for i := range works {
			// the catalogue knows more about these
			var known bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM works WHERE mbid=?)`, works[i].MBID).Scan(&known); err != nil {
				return fmt.Errorf("find work: %w", err)
			}
			if known {
				continue
			}
			if err := storeWork(ctx, prepared, composerID, &work{Composition: works[i], extra: true}); err != nil {
				return fmt.Errorf("store work: %w", err)
			}
		}
		return nil
	})
}

// changeWorks also works out again where the works belong
func (f *Finder) changeWorks(ctx context.Context, composerID int, do func(*sql.Tx) error) error {
	return f.inTx(ctx, func(tx *sql.Tx) error {
		if err := do(tx); err != nil {
			return err
		}
		if err := placeWorks(ctx, tx, composerID); err != nil {
			return err
		}
		// there can be new ones, which nobody asked about the opening bars of
		if _, err := tx.ExecContext(ctx, `UPDATE classical_lookups SET answer='', retry=0
			WHERE kind=? AND mbid=(SELECT mbid FROM composers WHERE id=?)`, askIncipits, composerID); err != nil {
			return fmt.Errorf("repeat lookup of incipits: %w", err)
		}
		return nil
	})
}

const workQuery = `SELECT id, mbid, kind, parent, coalesce(position, 0), variant, variant_of, listed, extra, name, part, numeral, coalesce(number, '') FROM works `

// eachWork gets the works of a composer, with what a resolver needs
func eachWork(ctx context.Context, tx *sql.Tx, composerID int, do func(w *work)) error {
	return queryWorks(ctx, tx, `WHERE composer_id=?`, composerID, do)
}

func queryWorks(ctx context.Context, tx *sql.Tx, where string, arg any, do func(w *work)) error {
	var w work
	return each(ctx, tx, workQuery+where, []any{arg},
		[]any{&w.id, &w.MBID, &w.Kind, &w.Parent, &w.Position, &w.Variant, &w.VariantOf, &w.Listed, &w.extra, &w.Name, &w.Part, &w.Numeral, &w.Number},
		func() { do(new(w)) })
}

// placeWorks works out which piece each work of a composer belongs to, and those of others that are made from them
func placeWorks(ctx context.Context, tx *sql.Tx, composerID int) error {
	composers := []int{composerID}
	var other int
	if err := each(ctx, tx, `SELECT DISTINCT variant.composer_id FROM works JOIN works variant ON variant.variant_of=works.mbid AND variant.variant_of<>''
		WHERE works.composer_id=?1 AND variant.composer_id<>?1`, []any{composerID}, []any{&other}, func() { composers = append(composers, other) }); err != nil {
		return fmt.Errorf("get composers of variants: %w", err)
	}
	byMBID := map[string]*work{"": nil}
	var works []*work
	for _, id := range composers {
		if err := eachWork(ctx, tx, id, func(w *work) {
			byMBID[w.MBID] = w
			works = append(works, w)
		}); err != nil {
			return fmt.Errorf("get works: %w", err)
		}
	}
	var getErr error
	get := resolver(func(mbid string) *work {
		if _, ok := byMBID[mbid]; !ok { // the original is by someone else
			byMBID[mbid] = nil
			getErr = cmp.Or(getErr, queryWorks(ctx, tx, `WHERE mbid=?`, mbid, func(w *work) { byMBID[mbid] = w }))
		}
		return byMBID[mbid]
	})

	update, err := tx.PrepareContext(ctx, `UPDATE works SET (piece_id, movement_id, version, place, within)=(?1, ?2, ?3, ?4, ?5)
		WHERE id=?6 AND (piece_id, movement_id, version, place, within) IS NOT (?1, ?2, ?3, ?4, ?5)`)
	if err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	defer update.Close()
	for _, w := range works {
		p := get.resolve(w)
		if getErr != nil {
			return fmt.Errorf("get original: %w", getErr)
		}
		var movementID any
		if p.movement != nil {
			movementID = p.movement.id
		}
		if _, err := update.ExecContext(ctx, p.piece.id, movementID, p.version, toJSON(p.path), toJSON(p.within), w.id); err != nil {
			return fmt.Errorf("place work: %w", err)
		}
	}
	return nil
}

// worksOf returns all works that are stored of a composer, with the ID that each MBID has here
func (f *Finder) worksOf(ctx context.Context, composer string) (ids map[string]int, mbids []string, err error) {
	res, err := f.db.QueryContext(ctx, `SELECT id, mbid FROM works WHERE composer_id=(SELECT id FROM composers WHERE mbid=?) ORDER BY id`, composer)
	if err != nil {
		return nil, nil, fmt.Errorf("get works: %w", err)
	}
	defer res.Close()
	ids = map[string]int{}
	for res.Next() {
		var id int
		var mbid string
		if err := res.Scan(&id, &mbid); err != nil {
			return nil, nil, fmt.Errorf("scan work: %w", err)
		}
		ids[mbid], mbids = id, append(mbids, mbid)
	}
	return ids, mbids, res.Err()
}

// storeIncipits keeps what there is for works that the shim doesn't know now
func (f *Finder) storeIncipits(ctx context.Context, ids map[string]int, incipits []lastfm.Incipit) error {
	return f.inTx(ctx, func(tx *sql.Tx) error {
		prepared, err := tx.PrepareContext(ctx, `INSERT INTO incipits (work_id, status, format, notation, voice, is_other, source, url, license)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (work_id) DO UPDATE SET
			(status, format, notation, voice, is_other, source, url, license)=
				(excluded.status, excluded.format, excluded.notation, excluded.voice, excluded.is_other, excluded.source, excluded.url, excluded.license)
			WHERE (status, format, notation, voice, is_other, source, url, license) IS NOT
				(excluded.status, excluded.format, excluded.notation, excluded.voice, excluded.is_other, excluded.source, excluded.url, excluded.license)`)
		if err != nil {
			return fmt.Errorf("prepare: %w", err)
		}
		defer prepared.Close()
		for _, i := range incipits {
			id, ok := ids[i.MBID]
			if !ok || i.Status == statusUnknown {
				continue
			}
			if _, err := prepared.ExecContext(ctx, id, i.Status, i.Format, i.Notation, i.Voice, i.Of != "", i.Source, i.URL, i.License); err != nil {
				return fmt.Errorf("store incipit: %w", err)
			}
		}
		return nil
	})
}

// storePerformers replaces who plays on a release
func (f *Finder) storePerformers(ctx context.Context, release string, recordings []lastfm.Recording) error {
	return f.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM recordings WHERE release=?`, release); err != nil {
			return fmt.Errorf("delete old recordings: %w", err)
		}
		for _, r := range recordings {
			if _, err := tx.ExecContext(ctx, `INSERT INTO recordings (release, mbid, begin, end, place) VALUES (?, ?, ?, ?, ?)`,
				release, r.MBID, r.Begin, r.End, r.Place); err != nil {
				return fmt.Errorf("store recording: %w", err)
			}
			for i, p := range r.Performers {
				name := p.Credited
				if name == "" {
					name = p.Name
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO recording_performers (release, recording, position, mbid, name, sort_name, role, plays, solo)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, release, r.MBID, i, p.MBID, name, p.SortName, p.Role, toJSON(p.Plays), p.Solo); err != nil {
					return fmt.Errorf("store performer: %w", err)
				}
			}
		}
		return nil
	})
}

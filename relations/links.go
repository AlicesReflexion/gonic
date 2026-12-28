package relations

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"slices"
	"time"

	"go.senan.xyz/gonic/db"
)

const (
	linkInterval = 10 * time.Minute // while there are more songs to ask about
	linkCheck    = 10 * time.Second
	linkBatch    = 500 // links in one transaction
)

const coverOf = "cover_of"

// linkTypes are the types of links, with the name that the shim has for the other direction. "A samples
// B" and "B sampled_by A" are the same link
var linkTypes = map[string]string{ //nolint:gochecknoglobals
	"samples":         "sampled_by",
	"interpolates":    "interpolated_by",
	coverOf:           "covered_by",
	"remix_of":        "remixed_by",
	"mashes_up":       "mashed_up_by",
	"live_version_of": "has_live_version",
	"edit_of":         "has_edit",
	"instrumental_of": "has_instrumental",
	"acapella_of":     "has_acapella",
	"karaoke_of":      "has_karaoke",
	"based_on":        "",
}

var reverseTypes = func() map[string]string { //nolint:gochecknoglobals
	ret := map[string]string{}
	for linkType, reverse := range linkTypes {
		if reverse != "" {
			ret[reverse] = linkType
		}
	}
	return ret
}()

// link is a relation between two songs of the library
type link struct {
	from, to int
	linkType string
}

// runLinks updates the links now and then while there are new answers, and after scans, until ctx is done
func (f *Finder) runLinks(ctx context.Context) {
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(linkCheck):
		}
		if f.isScanning() || (f.isAsking() && time.Since(last) < linkInterval) || !f.needsLinks() {
			continue
		}
		last = time.Now()
		if err := f.updateLinks(ctx); err != nil && ctx.Err() == nil {
			log.Printf("error linking songs: %v", err)
			f.unlinked.Store(true)
		}
	}
}

// needsLinks returns whether there are answers or a scan that the links don't know about yet. a scan that
// only removes songs leads to no new answers, but another copy of such a song can take over its links
func (f *Finder) needsLinks() bool {
	scan, err := f.dbc.GetSetting(db.LastScanTime)
	if err != nil {
		log.Printf("error getting last scan time: %v", err)
		return false
	}
	isScanned := scan != f.linkedScan
	f.linkedScan = scan
	return f.unlinked.Swap(false) || isScanned
}

func (f *Finder) isAsking() bool {
	return slices.ContainsFunc(f.sources, func(s *source) bool { return s.asking.Load() })
}

// updateLinks works out all links from the answers and what is in the library now, and stores what is
// different. that takes a moment, but nothing has to keep track of which links a new or changed song has
// an effect on
func (f *Finder) updateLinks(ctx context.Context) error {
	if started, err := f.IsStarted(); err != nil || !started {
		return err
	}
	want, have, err := f.findLinks(ctx)
	if err != nil {
		return err
	}
	var gone []int
	for l, id := range have {
		if _, ok := want[l]; !ok {
			gone = append(gone, id)
		}
	}
	var added []link
	for l := range want {
		if _, ok := have[l]; !ok {
			added = append(added, l)
		}
	}

	for chunk := range slices.Chunk(gone, linkBatch) {
		if err := f.inTx(ctx, func(tx *sql.Tx) error {
			for _, id := range chunk {
				if _, err := tx.ExecContext(ctx, `DELETE FROM song_links WHERE id=?`, id); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("delete links: %w", err)
		}
	}
	for chunk := range slices.Chunk(added, linkBatch) {
		if err := f.inTx(ctx, func(tx *sql.Tx) error {
			for _, l := range chunk {
				if _, err := tx.ExecContext(ctx, `INSERT INTO song_links (from_id, to_id, type) VALUES (?, ?, ?)`, l.from, l.to, l.linkType); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("add links: %w", err)
		}
	}
	if len(added)+len(gone) > 0 {
		log.Printf("updated links between songs, +%d -%d", len(added), len(gone))
	}
	return nil
}

func (f *Finder) inTx(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// findLinks returns the links there should be, and those that are stored, with their IDs
func (f *Finder) findLinks(ctx context.Context) (map[link]struct{}, map[link]int, error) {
	tx, err := f.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	m := newMatcher()
	var t track
	var artist, title string
	if err := each(ctx, tx, `SELECT id, coalesce(tag_brainz_id, ''), coalesce(tag_track_artist, ''), coalesce(tag_title, '') FROM tracks`,
		[]any{&t.id, &t.mbid, &artist, &title}, func() { m.addTrack(t, artist, title) }); err != nil {
		return nil, nil, fmt.Errorf("get tracks: %w", err)
	}
	var trackID int
	var work string
	var cover bool
	if err := each(ctx, tx, `SELECT track_id, mbid, cover FROM song_works`,
		[]any{&trackID, &work, &cover}, func() { m.addWork(trackID, work, cover) }); err != nil {
		return nil, nil, fmt.Errorf("get works: %w", err)
	}
	m.linkCovers()
	var r relation
	if err := each(ctx, tx, `SELECT track_id, type, name, artist, mbid, work FROM song_relations`,
		[]any{&trackID, &r.relationType, &r.name, &r.artist, &r.mbid, &r.work}, func() { m.linkRelation(trackID, r) }); err != nil {
		return nil, nil, fmt.Errorf("get relations: %w", err)
	}

	have := map[link]int{}
	var id int
	var l link
	if err := each(ctx, tx, `SELECT id, from_id, to_id, type FROM song_links`,
		[]any{&id, &l.from, &l.to, &l.linkType}, func() { have[l] = id }); err != nil {
		return nil, nil, fmt.Errorf("get links: %w", err)
	}
	return m.links, have, nil
}

// each scans one row after the other into dest
func each(ctx context.Context, tx *sql.Tx, query string, dest []any, do func()) error {
	res, err := tx.QueryContext(ctx, query)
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

type track struct {
	id    int
	mbid  string
	title string   // titleKey
	leads []string // leadKeys, the whole credit first
}

func (t *track) sharesLead(leads []string) bool {
	return slices.ContainsFunc(t.leads, func(lead string) bool { return slices.Contains(leads, lead) })
}

// relation is an answer of a source
type relation struct {
	relationType, name, artist, mbid, work string
}

type nameKeys struct{ title, lead string }

// matcher finds the songs of the library that relations are about
type matcher struct {
	tracks    map[int]*track
	byMBID    map[string][]*track
	byName    map[nameKeys][]*track
	originals map[string][]*track // by work
	covers    map[string][]*track
	links     map[link]struct{}
}

func newMatcher() *matcher {
	return &matcher{
		tracks: map[int]*track{}, byMBID: map[string][]*track{}, byName: map[nameKeys][]*track{},
		originals: map[string][]*track{}, covers: map[string][]*track{}, links: map[link]struct{}{},
	}
}

func (m *matcher) addTrack(t track, artist, title string) {
	t.title, t.leads = titleKey(title), leadKeys(artist)
	m.tracks[t.id] = &t
	if t.mbid != "" {
		m.byMBID[t.mbid] = append(m.byMBID[t.mbid], &t)
	}
	for _, lead := range t.leads {
		key := nameKeys{t.title, lead}
		m.byName[key] = append(m.byName[key], &t)
	}
}

func (m *matcher) addWork(trackID int, work string, cover bool) {
	works := m.originals
	if cover {
		works = m.covers
	}
	works[work] = append(works[work], m.tracks[trackID])
}

// linkCovers links the covers of a work with its other performances
func (m *matcher) linkCovers() {
	for work, covers := range m.covers {
		for _, cover := range covers {
			for _, original := range m.originals[work] {
				m.add(cover, original, coverOf)
			}
		}
	}
}

func (m *matcher) linkRelation(trackID int, r relation) {
	t := m.tracks[trackID]
	linkType, reverse := reverseTypes[r.relationType]
	for _, other := range m.find(t, r) {
		if reverse {
			m.add(other, t, linkType)
		} else if _, ok := linkTypes[r.relationType]; ok {
			m.add(t, other, r.relationType)
		}
	}
}

// find returns the songs that t is related to. more than one if the library has the song several times
func (m *matcher) find(t *track, r relation) []*track {
	var found []*track
	if r.mbid != "" {
		found = append(found, m.byMBID[r.mbid]...)
	}
	if r.work != "" {
		found = append(found, m.originals[r.work]...)
	}
	if len(found) > 0 || r.artist == "" {
		return found
	}

	title, leads := titleKey(r.name), leadKeys(r.artist)
	if t.title == title && t.sharesLead(leads) {
		return nil // like the edit of a song with the same name. there is no telling them apart
	}
	for _, lead := range leads {
		found = append(found, m.byName[nameKeys{title, lead}]...)
	}
	// "Intro" by two artists isn't the one that is only by the first of them, if there are both
	isExact := func(other *track) bool { return other.leads[0] == leads[0] }
	if slices.ContainsFunc(found, isExact) {
		found = slices.DeleteFunc(found, func(other *track) bool { return !isExact(other) })
	}
	return found
}

func (m *matcher) add(from, to *track, linkType string) {
	if from.id == to.id || (from.mbid != "" && from.mbid == to.mbid) {
		return
	}
	// another version by the same artist, which is often missing the mark for a cover
	if linkType == coverOf && from.sharesLead(to.leads) {
		return
	}
	m.links[link{from.id, to.id, linkType}] = struct{}{}
}

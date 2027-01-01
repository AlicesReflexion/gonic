package classical

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/rainycape/unidecode"

	"go.senan.xyz/gonic/db"
)

// kinds of questions
const (
	askComposer  = "composer"
	askCatalogue = "catalogue"
	askIncipits  = "incipits"
	askWork      = "work"
	askRelease   = "release"
)

// what the shim says about a composer
const (
	yes    = "yes"
	no     = "no"
	unsure = "unsure"
)

// looksClassical finds titles like "Nocturne no. 2 in E‐flat major, op. 9 no. 2". many albums have no genre that
// gives them away. a few others match too, which only costs a question
var looksClassical = regexp.MustCompile(`(?i)\bop(?:us|\.)? ?(?:posth|\d)` +
	`|\b(?:BWV|BuxWV|HWV|TWV|RV|KV|WoO|RCT|WAB|TrV|Sz|BB|FP|JW|Wq|SWV)\.? ?(?:Anh|\d)|\bHob\.? ?[\dIVX]` +
	`|\b[KDLSBHPRCM]\. ?\d` +
	`|\bin [A-G](?:[ ‐-]?(?:sharp|flat)|♯|♭)? (?:major|minor)\b` +
	`|\b[A-H](?:is|es|s)?[‐-](?:dur|moll)\b` +
	`|\ben (?:ut|ré|mi|fa|sol|la|si)\b.* (?:majeur|mineur)\b` +
	`|(?:^|\P{L})(?:symphon|sinfoni|sonat|con[cz]ert|quartet|quatuor|étude|etude|prelude|prélude|nocturne|suite)\w*,? (?:no|nr|n°)\b\.? ?\d`)

// isPlaceholder is for artists like "[traditional]", who can have tens of thousands of works
func isPlaceholder(artist string) bool {
	return strings.HasPrefix(artist, "[")
}

type question struct {
	kind, mbid string
}

type planComposer struct {
	id              int
	name, sortName  string
	verdict         string
	manual          sql.NullBool
	automatic       bool // without what an admin says
	classical       bool
	was             struct{ automatic, classical bool }
	tracks, byGenre int // by this composer, and how many of them have a classical genre
}

type planLookup struct {
	album          int
	status, answer string
}

type planTrack struct {
	album     int
	byGenre   bool
	works     []planWork
	composers []planArtist
}

type planWork struct {
	mbid, title             string
	composer, pieceComposer int    // the same one, unless it is another version of someone's piece. 0 if it isn't stored
	original                string // what it is another version of, if that isn't stored
}

type planArtist struct {
	id         int
	name, mbid string
}

// planner works out what to ask about. it goes through the whole library each time, which takes a moment, but
// nothing has to keep track of what a new or changed song has an effect on
type planner struct {
	tracks    map[int]*planTrack
	releases  map[int]string           // albums with an MBID
	composers map[string]*planComposer // by MBID
	mbids     map[int]string           // of composers
	lookups   map[question]planLookup
	artists   map[string]int // by MBID

	want map[question]int // with the newest album
}

// plan stores what to ask about, whether composers are classical, and which artists they are. it also deletes
// what isn't needed anymore, like the works of composers who left the library
func (f *Finder) plan(ctx context.Context) error {
	p, err := f.loadPlanner(ctx)
	if err != nil {
		return err
	}
	p.classify()
	p.findQuestions()
	return f.inTx(ctx, func(tx *sql.Tx) error { return p.store(ctx, tx) })
}

func (f *Finder) loadPlanner(ctx context.Context) (*planner, error) {
	tx, err := f.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	p := &planner{tracks: map[int]*planTrack{}, releases: map[int]string{}, composers: map[string]*planComposer{}, mbids: map[int]string{},
		lookups: map[question]planLookup{}, artists: map[string]int{}, want: map[question]int{}}

	var trackID, albumID int
	var w planWork
	if err := each(ctx, tx, `SELECT track_id, album_id, song_works.mbid, song_works.name, coalesce(works.composer_id, 0), coalesce(pieces.composer_id, 0),
			iif(pieces.listed, '', coalesce(
				(SELECT works.variant_of WHERE works.variant_of<>'' AND works.variant_of NOT IN (SELECT mbid FROM works)),
				(SELECT pieces.variant_of WHERE pieces.variant_of NOT IN (SELECT mbid FROM works)), ''))
		FROM song_works JOIN tracks ON tracks.id=track_id LEFT JOIN works ON works.mbid=song_works.mbid LEFT JOIN works pieces ON pieces.id=works.piece_id`,
		nil, []any{&trackID, &albumID, &w.mbid, &w.title, &w.composer, &w.pieceComposer, &w.original}, func() {
			if p.tracks[trackID] == nil {
				p.tracks[trackID] = &planTrack{album: albumID}
			}
			p.tracks[trackID].works = append(p.tracks[trackID].works, w)
		}); err != nil {
		return nil, fmt.Errorf("get works of songs: %w", err)
	}
	// MusicBrainz doesn't know what every recording is
	byGenre := map[int]bool{}
	if err := each(ctx, tx, `SELECT id, album_id FROM tracks WHERE album_id IN (`+db.ClassicalAlbums+`)`, nil, []any{&trackID, &albumID}, func() {
		byGenre[albumID] = true
		if p.tracks[trackID] == nil {
			p.tracks[trackID] = &planTrack{album: albumID}
		}
	}); err != nil {
		return nil, fmt.Errorf("get classical albums: %w", err)
	}
	for _, t := range p.tracks {
		t.byGenre = byGenre[t.album]
	}
	var a planArtist
	if err := each(ctx, tx, `SELECT track_id, artists.id, name, music_brainz_id FROM track_credits JOIN artists ON artists.id=artist_id WHERE role=?`,
		[]any{db.RoleComposer}, []any{&trackID, &a.id, &a.name, &a.mbid}, func() {
			if t := p.tracks[trackID]; t != nil {
				t.composers = append(t.composers, a)
			}
		}); err != nil {
		return nil, fmt.Errorf("get composers of songs: %w", err)
	}
	var mbid string
	if err := each(ctx, tx, `SELECT id, tag_brainz_id FROM albums WHERE tag_brainz_id<>''`, nil, []any{&albumID, &mbid}, func() { p.releases[albumID] = mbid }); err != nil {
		return nil, fmt.Errorf("get releases: %w", err)
	}
	if err := each(ctx, tx, `SELECT id, music_brainz_id FROM artists WHERE music_brainz_id<>''`, nil, []any{&a.id, &mbid}, func() { p.artists[mbid] = a.id }); err != nil {
		return nil, fmt.Errorf("get artists: %w", err)
	}
	var c planComposer
	if err := each(ctx, tx, `SELECT id, mbid, name, sort_name, verdict, manual, automatic, classical FROM composers`, nil,
		[]any{&c.id, &mbid, &c.name, &c.sortName, &c.verdict, &c.manual, &c.was.automatic, &c.was.classical}, func() { p.composers[mbid], p.mbids[c.id] = new(c), mbid }); err != nil {
		return nil, fmt.Errorf("get composers: %w", err)
	}
	var q question
	var l planLookup
	if err := each(ctx, tx, `SELECT kind, mbid, album, status, answer FROM classical_lookups`, nil,
		[]any{&q.kind, &q.mbid, &l.album, &l.status, &l.answer}, func() { p.lookups[q] = l }); err != nil {
		return nil, fmt.Errorf("get lookups: %w", err)
	}
	return p, nil
}

// composer returns what is known about an artist by their MBID, which can be an old one
func (p *planner) composer(mbid string) *planComposer {
	if c := p.composers[mbid]; c != nil {
		return c
	}
	return p.composers[p.lookups[question{askComposer, mbid}].answer]
}

// classify decides who is a classical composer. an admin has the last word, and if the shim isn't sure, it is
// those whose songs mostly have a classical genre
func (p *planner) classify() {
	for _, t := range p.tracks {
		for c := range p.composersOf(t) {
			c.tracks++
			if t.byGenre {
				c.byGenre++
			}
		}
	}
	for _, c := range p.composers {
		c.automatic = c.verdict == yes
		if c.verdict == unsure {
			c.automatic = c.tracks > 0 && 2*c.byGenre >= c.tracks
		}
		c.classical = c.automatic
		if c.manual.Valid {
			c.classical = c.manual.Bool
		}
	}
}

// composersOf returns those in the tags. they may not have all, so for classical albums also those of the works. not
// for others, as it depends on this whether their works are known
func (p *planner) composersOf(t *planTrack) map[*planComposer]bool {
	ret := map[*planComposer]bool{}
	for _, a := range t.composers {
		ret[p.composer(a.mbid)] = true
	}
	if t.byGenre {
		for _, w := range t.works {
			ret[p.composers[p.mbids[w.composer]]] = true
			ret[p.composer(p.lookups[question{askWork, w.mbid}].answer)] = true
		}
	}
	delete(ret, nil)
	return ret
}

func (p *planner) findQuestions() {
	for _, t := range p.tracks {
		p.askAboutTrack(t)
	}
	for mbid, c := range p.composers {
		if c.manual.Valid { // for when more of their music is added
			p.ask(askComposer, mbid, 0)
		}
	}
	// composers that a work led to
	for q, album := range p.want {
		if answer := p.lookups[q].answer; q.kind == askWork && answer != "" {
			p.ask(askComposer, answer, album)
		}
	}
	for q, album := range p.want {
		if c := p.composer(q.mbid); q.kind == askComposer && c != nil && c.classical {
			mbid := q.mbid
			if p.composers[mbid] == nil {
				mbid = p.lookups[q].answer
			}
			p.ask(askCatalogue, mbid, album)
			if p.isLoaded(mbid) {
				p.ask(askIncipits, mbid, album)
			}
		}
	}
}

func (p *planner) ask(kind, mbid string, album int) {
	q := question{kind, mbid}
	p.want[q] = max(p.want[q], album)
}

func (p *planner) askAboutTrack(t *planTrack) {
	var hasPiece, isOpen, byClassical, isKnown bool
	for _, w := range t.works {
		hasPiece = hasPiece || w.pieceComposer != 0
	}
	for _, a := range t.composers {
		if a.mbid == "" || isPlaceholder(a.name) || p.lookups[question{askComposer, a.mbid}].status == statusUnknown {
			continue
		}
		c := p.composer(a.mbid)
		isKnown = true
		switch {
		case c == nil:
			isOpen = true
		case c.classical:
			byClassical = true
			isOpen = isOpen || !p.isLoaded(a.mbid)
		}
	}
	// the titles last, as it takes a while to look at those of a whole library
	if !hasPiece && !t.byGenre && !byClassical &&
		!slices.ContainsFunc(t.works, func(w planWork) bool { return looksClassical.MatchString(w.title) }) {
		return
	}
	for _, a := range t.composers {
		if a.mbid != "" && !isPlaceholder(a.name) {
			p.ask(askComposer, a.mbid, t.album)
		}
	}
	if release := p.releases[t.album]; hasPiece && release != "" {
		p.ask(askRelease, release, t.album)
	}
	for _, w := range t.works {
		if w.original != "" {
			p.ask(askWork, w.original, t.album)
		}
		switch {
		case w.pieceComposer != 0:
			// they may not be in the tags
			p.ask(askComposer, p.mbids[w.composer], t.album)
			p.ask(askComposer, p.mbids[w.pieceComposer], t.album)
		case !isOpen && (byClassical || !isKnown):
			// the catalogues don't have it, or the tags don't say whose it is
			p.ask(askWork, w.mbid, t.album)
		}
	}
}

// isLoaded returns whether there is a catalogue, even if it is an old one
func (p *planner) isLoaded(composer string) bool {
	for _, mbid := range []string{composer, p.lookups[question{askComposer, composer}].answer} {
		if l, ok := p.lookups[question{askCatalogue, mbid}]; ok && (l.status == statusOK || l.status == statusUnknown || l.answer != "") {
			return true
		}
	}
	return false
}

func (p *planner) store(ctx context.Context, tx *sql.Tx) error {
	for q, l := range p.lookups {
		album, ok := p.want[q]
		switch {
		case !ok:
			if _, err := tx.ExecContext(ctx, `DELETE FROM classical_lookups WHERE kind=? AND mbid=?`, q.kind, q.mbid); err != nil {
				return fmt.Errorf("delete lookup: %w", err)
			}
		case album != l.album:
			if _, err := tx.ExecContext(ctx, `UPDATE classical_lookups SET album=? WHERE kind=? AND mbid=?`, album, q.kind, q.mbid); err != nil {
				return fmt.Errorf("update lookup: %w", err)
			}
		}
		// its composer wasn't classical then, or the catalogue wasn't loaded
		if c := p.composer(l.answer); ok && q.kind == askWork && l.status == statusOK && c != nil && c.classical && p.isLoaded(l.answer) {
			if _, err := tx.ExecContext(ctx, `UPDATE classical_lookups SET status=?, retry=0 WHERE kind=? AND mbid=?`, statusAgain, q.kind, q.mbid); err != nil {
				return fmt.Errorf("repeat lookup: %w", err)
			}
		}
	}
	for q, album := range p.want {
		if _, ok := p.lookups[q]; !ok {
			if _, err := tx.ExecContext(ctx, `INSERT INTO classical_lookups (kind, mbid, album) VALUES (?, ?, ?)`, q.kind, q.mbid, album); err != nil {
				return fmt.Errorf("add lookup: %w", err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM recordings WHERE release NOT IN (SELECT mbid FROM classical_lookups WHERE kind=?)`, askRelease); err != nil {
		return fmt.Errorf("delete recordings: %w", err)
	}
	return p.storeComposers(ctx, tx)
}

func (p *planner) storeComposers(ctx context.Context, tx *sql.Tx) error {
	needed := map[int]bool{}
	for q := range p.want {
		if c := p.composer(q.mbid); q.kind == askComposer && c != nil {
			needed[c.id] = true
		}
	}
	for _, c := range p.composers {
		if !needed[c.id] {
			if _, err := tx.ExecContext(ctx, `DELETE FROM composers WHERE id=?`, c.id); err != nil {
				return fmt.Errorf("delete composer: %w", err)
			}
			continue
		}
		if c.automatic != c.was.automatic || c.classical != c.was.classical {
			if _, err := tx.ExecContext(ctx, `UPDATE composers SET automatic=?, classical=? WHERE id=?`, c.automatic, c.classical, c.id); err != nil {
				return fmt.Errorf("update composer: %w", err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM works WHERE composer_id IN (SELECT id FROM composers WHERE NOT classical)`); err != nil {
		return fmt.Errorf("delete works: %w", err)
	}

	type link struct{ composer, artist int }
	want, have := map[link]bool{}, map[link]bool{}
	for artist, c := range p.composerArtists() {
		if needed[c] {
			want[link{c, artist}] = true
		}
	}
	var l link
	if err := each(ctx, tx, `SELECT composer_id, artist_id FROM composer_artists`, nil, []any{&l.composer, &l.artist}, func() { have[l] = true }); err != nil {
		return fmt.Errorf("get artists: %w", err)
	}
	for l := range have {
		if !want[l] {
			if _, err := tx.ExecContext(ctx, `DELETE FROM composer_artists WHERE composer_id=? AND artist_id=?`, l.composer, l.artist); err != nil {
				return fmt.Errorf("unlink artist: %w", err)
			}
		}
	}
	for l := range want {
		if !have[l] {
			if _, err := tx.ExecContext(ctx, `INSERT INTO composer_artists (composer_id, artist_id) VALUES (?, ?)`, l.composer, l.artist); err != nil {
				return fmt.Errorf("link artist: %w", err)
			}
		}
	}
	return nil
}

// composerArtists returns which artist is which composer. those without an MBID are the composer whose pieces
// they are credited for, and whose name they have, as there are also some like "Anonymous". if there are several
// of that name, they are nobody. songs with several composers don't tell who is who
func (p *planner) composerArtists() map[int]int {
	ret := map[int]int{}
	for mbid, artist := range p.artists {
		if c := p.composer(mbid); c != nil {
			ret[artist] = c.id
		}
	}
	const several = -1
	for _, t := range p.tracks {
		if len(t.composers) != 1 || t.composers[0].mbid != "" {
			continue
		}
		artist := t.composers[0].id
		for _, w := range t.works {
			c := p.composers[p.mbids[w.pieceComposer]]
			if c == nil || !hasName(t.composers[0].name, c.name, c.sortName) {
				continue
			}
			if id, ok := ret[artist]; ok && id != w.pieceComposer {
				ret[artist] = several
			} else {
				ret[artist] = w.pieceComposer
			}
		}
	}
	maps.DeleteFunc(ret, func(_, id int) bool { return id == several })
	return ret
}

// hasName returns whether an artist has the family name of a composer, in any spelling of the rest: "Chopin,
// Fryderyk" and "Frédéric Chopin"
func hasName(artist, name, sortName string) bool {
	words := func(s string) []string {
		return strings.FieldsFunc(strings.ToLower(unidecode.Unidecode(s)), func(r rune) bool { return !unicode.IsLetter(r) })
	}
	family, _, _ := strings.Cut(sortName, ",")
	names := words(family)
	if all := words(name); len(all) > 0 { // the sort name can be in another script
		names = append(names, all[len(all)-1])
	}
	return slices.ContainsFunc(words(artist), func(word string) bool { return slices.Contains(names, word) })
}

package classical

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/deps"
	"go.senan.xyz/gonic/lastfm"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

// fixture is a library, and the shim
type fixture struct {
	*Finder
	t        *testing.T
	answers  int64
	scanning bool

	composers     map[string]lastfm.ComposerInfo
	catalogues    map[string]lastfm.Compositions
	works         map[string]lastfm.Compositions
	performers    map[string]lastfm.Performers
	incipits      lastfm.Incipits
	err           error
	asked         []string // without the next ones
	askedIncipits []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dbc, err := db.NewMock(deps.DBDriverOptions())
	require.NoError(t, err)
	t.Cleanup(func() { dbc.Close() })
	f := &fixture{t: t, composers: map[string]lastfm.ComposerInfo{}, catalogues: map[string]lastfm.Compositions{},
		works: map[string]lastfm.Compositions{}, performers: map[string]lastfm.Performers{}}
	f.Finder = New(dbc, f, f, func() bool { return f.scanning })
	return f
}

func (f *fixture) IsStarted() (bool, error) { return true, nil }
func (f *fixture) Answers() int64           { return f.answers }

// lookup is what the shim says if the test didn't say more
func lookup(l lastfm.Lookup, mbid string, known bool) lastfm.Lookup {
	if l.Current == "" {
		l.Current = mbid
	}
	if l.Status == "" {
		l.Status = statusUnknown
		if known {
			l.Status = statusOK
		}
	}
	return l
}

func (f *fixture) ComposerGetInfo(_ context.Context, mbid string) (lastfm.ComposerInfo, error) {
	f.asked = append(f.asked, "composer "+mbid)
	a, ok := f.composers[mbid]
	a.Lookup = lookup(a.Lookup, mbid, ok)
	a.MBID = a.Current
	return a, f.err
}

func (f *fixture) ComposerGetWorks(_ context.Context, mbid string, page int) (lastfm.Compositions, error) {
	f.asked = append(f.asked, fmt.Sprintf("catalogue %s %d", mbid, page))
	a, ok := f.catalogues[mbid]
	a.Lookup = lookup(a.Lookup, mbid, ok)
	a.Composer.MBID = mbid
	const perPage = 3
	a.TotalPages = (len(a.Works) + perPage - 1) / perPage
	a.Works = a.Works[min((page-1)*perPage, len(a.Works)):min(page*perPage, len(a.Works))]
	return a, f.err
}

func (f *fixture) WorkGetInfo(_ context.Context, mbid string) (lastfm.Compositions, error) {
	f.asked = append(f.asked, "work "+mbid)
	a, ok := f.works[mbid]
	a.Lookup = lookup(a.Lookup, mbid, ok)
	return a, f.err
}

func (f *fixture) AlbumGetPerformers(_ context.Context, mbid string) (lastfm.Performers, error) {
	f.asked = append(f.asked, "release "+mbid)
	a, ok := f.performers[mbid]
	a.Lookup = lookup(a.Lookup, mbid, ok)
	return a, f.err
}

func (f *fixture) WorkGetIncipits(_ context.Context, mbids []string) (lastfm.Incipits, error) {
	f.askedIncipits = append(f.askedIncipits, strings.Join(mbids, ","))
	ret := lastfm.Incipits{Updated: f.incipits.Updated}
	for _, mbid := range mbids {
		i := lastfm.Incipit{MBID: mbid, Status: statusUnknown}
		for _, known := range f.incipits.Incipits {
			if known.MBID == mbid {
				i = known
			}
		}
		ret.Incipits = append(ret.Incipits, i)
	}
	return ret, f.err
}

// run asks until nothing is due, and returns what it asked
func (f *fixture) run() []string {
	f.t.Helper()
	f.asked, f.askedIncipits = nil, nil
	for range 200 {
		pause, err := f.step(f.t.Context())
		require.NoError(f.t, err)
		if pause > 0 {
			return f.asked
		}
	}
	require.Fail(f.t, "it doesn't stop asking", f.asked)
	return nil
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	require.NoError(f.t, f.dbc.Exec(query, args...).Error)
}

// makeDue has everything asked again that has an answer
func (f *fixture) makeDue() { f.exec(`UPDATE classical_lookups SET retry=0`) }

// rows returns the columns joined with a |
func (f *fixture) rows(query string, args ...any) []string {
	f.t.Helper()
	rows, err := f.db.Query(query, args...)
	require.NoError(f.t, err)
	defer rows.Close()
	columns, err := rows.Columns()
	require.NoError(f.t, err)
	var ret []string
	for rows.Next() {
		cells, dest := make([]*string, len(columns)), make([]any, len(columns))
		for i := range cells {
			dest[i] = &cells[i]
		}
		require.NoError(f.t, rows.Scan(dest...))
		var row []string
		for _, cell := range cells {
			if cell == nil {
				cell = new("-")
			}
			row = append(row, *cell)
		}
		ret = append(ret, strings.Join(row, "|"))
	}
	require.NoError(f.t, rows.Err())
	return ret
}

func (f *fixture) addAlbum(name, genre string) *db.Album {
	f.t.Helper()
	album := &db.Album{RightPath: name, TagTitle: name, TagBrainzID: "album-" + name}
	require.NoError(f.t, f.dbc.Create(album).Error)
	if genre != "" {
		g := db.Genre{}
		require.NoError(f.t, f.dbc.FirstOrCreate(&g, db.Genre{Name: genre}).Error)
		f.exec(`INSERT INTO album_genres (album_id, genre_id) VALUES (?, ?)`, album.ID, g.ID)
	}
	return album
}

func (f *fixture) artist(name, mbid string) int {
	f.t.Helper()
	var a db.Artist
	require.NoError(f.t, f.dbc.FirstOrCreate(&a, db.Artist{Name: name, MusicBrainzID: mbid}).Error)
	return a.ID
}

// addSong adds a song that performs a work. composers are names, or "name=mbid"
func (f *fixture) addSong(album *db.Album, title, work string, composers ...string) int {
	f.t.Helper()
	track := &db.Track{AlbumID: album.ID, Filename: title + work, TagTitle: title, TagBrainzID: "rec-" + work}
	require.NoError(f.t, f.dbc.Create(track).Error)
	f.exec(`INSERT INTO song_works (track_id, mbid, name, cover) VALUES (?, ?, ?, 0)`, track.ID, work, title)
	for _, composer := range composers {
		name, mbid, _ := strings.Cut(composer, "=")
		f.exec(`INSERT INTO track_credits (track_id, artist_id, role) VALUES (?, ?, 'composer')`, track.ID, f.artist(name, mbid))
	}
	f.answers++
	return track.ID
}

// songs returns the piece and the movement that songs belong to
func (f *fixture) songs() []string {
	f.t.Helper()
	return f.rows(`SELECT tracks.tag_title, composers.name, piece.name, movement.name, works.version, works.place, works.within FROM song_works
		JOIN tracks ON tracks.id=track_id JOIN works ON works.mbid=song_works.mbid JOIN works piece ON piece.id=works.piece_id
		JOIN composers ON composers.id=piece.composer_id LEFT JOIN works movement ON movement.id=works.movement_id ORDER BY tracks.id`)
}

func composition(kind, mbid, parent string, position int) lastfm.Composition {
	return lastfm.Composition{Named: lastfm.Named{MBID: mbid, Name: mbid}, Kind: kind, Parent: parent, Position: position, Listed: kind != movement}
}

func variant(w lastfm.Composition, kind, of string) lastfm.Composition {
	w.Variant, w.VariantOf, w.Listed = kind, of, false
	return w
}

func (f *fixture) addComposer(mbid, name, classical string, works ...lastfm.Composition) {
	f.composers[mbid] = lastfm.ComposerInfo{Named: lastfm.Named{Name: name}, SortName: name, Classical: classical}
	f.catalogues[mbid] = lastfm.Compositions{Updated: time.Now().Unix(), Works: works,
		Composer: lastfm.Composer{Named: lastfm.Named{Name: name}, Born: "1685-03-21", Begin: 1703, End: 1750, Periods: []string{"Baroque music"}}}
}

func TestPieces(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.addComposer("bach", "Bach", yes,
		composition(collection, "sonatas", "", 0),
		composition(piece, "sonata", "sonatas", 1),
		composition(movement, "sonata-1", "sonata", 1),
		composition(movement, "sonata-2", "sonata", 2),
		composition(piece, "mass", "", 0),
		composition(movement, "mass-2", "mass", 2),
		lastfm.Composition{Named: lastfm.Named{MBID: "mass-2-3", Name: "Mass: Credo: Et incarnatus"}, Kind: movement, Parent: "mass-2", Position: 3, Numeral: "III", Part: "Et incarnatus"},
		// each movement of this arrangement is a work of its own
		variant(composition(piece, "flute-1", "", 0), "arrangement", "sonata-1"),
		variant(composition(piece, "flute-2", "", 0), "arrangement", "sonata-2"),
		// a version of the whole mass, with its own movements
		variant(composition(piece, "completion", "", 0), "version", "mass"),
		composition(movement, "completion-4", "completion", 4),
		variant(composition(piece, "entered twice", "", 0), duplicate, "sonata"),
		// nobody would see these
		variant(composition(piece, "ringtone", "", 0), "arrangement", "sonata"),
		composition(movement, "ringtone-1", "ringtone", 1),
	)
	album := f.addAlbum("album", "Classical")
	bach := "Bach=bach"
	f.addSong(album, "one", "sonata-1", bach)
	f.addSong(album, "deep", "mass-2-3", bach)
	f.addSong(album, "whole", "sonata", bach)
	f.addSong(album, "all", "sonatas", bach)
	f.addSong(album, "flute", "flute-2", bach)
	f.addSong(album, "completed", "completion-4", bach)
	f.addSong(album, "twice", "entered twice", bach)

	require.Equal(t, []string{"composer bach", "catalogue bach 1", "catalogue bach 2", "catalogue bach 3", "catalogue bach 4", "catalogue bach 5", "release album-album"}, f.run())
	want := []string{
		`one|Bach|sonata|sonata-1||[1]|[]`,
		`deep|Bach|mass|Mass: Credo: Et incarnatus||[2,3]|["mass-2"]`,
		`whole|Bach|sonata|-||[]|[]`,
		`all|Bach|sonatas|-||[]|[]`,
		`flute|Bach|sonata|sonata-2|arrangement|[2]|[]`,
		`completed|Bach|mass|completion-4|version|[4]|[]`,
		`twice|Bach|sonata|-||[]|[]`,
	}
	require.Equal(t, want, f.songs())
	require.Equal(t, []string{"0"}, f.rows(`SELECT count(*) FROM works WHERE mbid LIKE 'ringtone%' OR mbid='flute-1'`))
	require.Equal(t, []string{`Bach|1685-03-21|1703|1750|["Baroque music"]|1`}, f.rows(`SELECT name, born, begin_year, end_year, periods, +classical FROM composers`))

	// nothing is asked again, not even after a restart or a scan
	require.Empty(t, f.run())
	f.Finder = New(f.dbc, f, f, func() bool { return f.scanning })
	require.Empty(t, f.run())
	require.NoError(t, f.dbc.SetSetting(db.LastScanTime, "2"))
	require.Empty(t, f.run())
	require.Equal(t, want, f.songs())

	// another recording needs no question about its pieces
	f.addSong(f.addAlbum("new", ""), "two", "sonata-2", bach)
	require.Equal(t, []string{"release album-new"}, f.run())
	require.Contains(t, f.songs(), `two|Bach|sonata|sonata-2||[2]|[]`)
}

// the same catalogue again changes nothing, and a new one replaces it
func TestRefresh(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	works := []lastfm.Composition{composition(piece, "one", "", 0), composition(movement, "one-1", "one", 1), composition(piece, "two", "", 0)}
	f.addComposer("bach", "Bach", yes, works...)
	f.addSong(f.addAlbum("album", ""), "Invention, op. 1", "one-1", "Bach=bach")
	f.run()
	ids := f.rows(`SELECT mbid, id FROM works ORDER BY id`)
	require.Len(t, ids, 3)
	f.exec(`DELETE FROM library_dirty`)

	// the shim still has the old one
	f.makeDue()
	require.Equal(t, []string{"composer bach", "catalogue bach 1", "release album-album"}, f.run())
	c := f.catalogues["bach"]
	c.Updated++
	f.catalogues["bach"] = c
	f.makeDue()
	f.run()
	require.Equal(t, ids, f.rows(`SELECT mbid, id FROM works ORDER BY id`))
	require.Empty(t, f.rows(`SELECT * FROM library_dirty WHERE kind<>?`, db.LibraryComposer)) // so clients don't get them again

	// one is new, one changed its name, and the piece of the song was merged with that
	works[2].Name = "another name"
	moved := composition(movement, "one-1", "two", 1)
	c.Works, c.Updated = []lastfm.Composition{works[2], moved, composition(piece, "three", "", 0)}, c.Updated+1
	f.catalogues["bach"] = c
	f.makeDue()
	f.run()
	require.Equal(t, []string{"one-1|one-1", "two|another name", "three|three"}, f.rows(`SELECT mbid, name FROM works ORDER BY id`))
	require.Equal(t, []string{`Invention, op. 1|Bach|another name|one-1||[1]|[]`}, f.songs())

	// and the movement was merged with another one
	c.Works, c.Updated = []lastfm.Composition{works[2], composition(movement, "two-2", "two", 2)}, c.Updated+1
	f.catalogues["bach"] = c
	f.works["one-1"] = lastfm.Compositions{Lookup: lastfm.Lookup{Current: "two-2"}, Composer: lastfm.Composer{Named: lastfm.Named{MBID: "bach"}}, Works: c.Works}
	f.makeDue()
	f.run()
	require.Equal(t, []string{`Invention, op. 1|Bach|another name|two-2||[2]|[]`}, f.songs())
	require.Equal(t, []string{"two|0", "two-2|0"}, f.rows(`SELECT mbid, +extra FROM works ORDER BY mbid`))
}

// arrangements lead to the original, whoever they are by
func TestOriginals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.addComposer("bach", "Bach", yes, variant(composition(piece, "bwv", "", 0), "arrangement", "concerto"))
	marcello := lastfm.Composer{Named: lastfm.Named{MBID: "marcello"}}
	f.works["concerto"] = lastfm.Compositions{Composer: marcello, Works: []lastfm.Composition{composition(piece, "concerto", "", 0)}}
	f.works["nameless"] = lastfm.Compositions{Works: []lastfm.Composition{variant(composition(piece, "nameless", "", 0), "arrangement", "concerto")}}
	f.addComposer("marcello", "Marcello", yes, composition(piece, "concerto", "", 0), composition(piece, "sonata", "", 0))
	album := f.addAlbum("album", "Classical")
	f.addSong(album, "a", "bwv", "Bach=bach")
	f.addSong(album, "b", "nameless")
	f.run()
	require.Equal(t, []string{`a|Marcello|concerto|-|arrangement|[]|[]`, `b|Marcello|concerto|-|arrangement|[]|[]`}, f.songs())
	require.Equal(t, []string{"bwv", "concerto", "nameless", "sonata"}, f.rows(`SELECT mbid FROM works ORDER BY mbid`))

	f.makeDue()
	f.run()
	require.Len(t, f.songs(), 2)
	require.Empty(t, f.run())
}

// what the tags don't say comes from the works
func TestWithoutTags(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.addComposer("faure", "Gabriel Fauré", yes, composition(piece, "pavane", "", 0), composition(piece, "requiem", "", 0))
	f.works["pavane"] = lastfm.Compositions{Composer: lastfm.Composer{Named: lastfm.Named{MBID: "faure"}}, Works: []lastfm.Composition{composition(piece, "pavane", "", 0)}}
	// an arrangement that is only known by itself, and a work that was merged
	arrangement := variant(composition(piece, "jazz", "", 0), "arrangement", "pavane")
	f.works["jazz"] = lastfm.Compositions{Composer: lastfm.Composer{Named: lastfm.Named{MBID: "faure"}}, Works: []lastfm.Composition{arrangement}}
	f.works["old"] = lastfm.Compositions{Lookup: lastfm.Lookup{Current: "requiem"}, Composer: lastfm.Composer{Named: lastfm.Named{MBID: "faure"}}, Works: []lastfm.Composition{composition(piece, "requiem", "", 0)}}
	f.addComposer("singer", "Singer", no)
	f.works["song"] = lastfm.Compositions{Composer: lastfm.Composer{Named: lastfm.Named{MBID: "singer"}}, Works: []lastfm.Composition{composition(piece, "song", "", 0)}}

	album := f.addAlbum("album", "Modern Classical")
	f.addSong(album, "Pavane", "pavane", "Fauré")
	f.addSong(album, "Requiem", "old", "Fauré", "Arranger")
	f.addSong(album, "Jazz", "jazz", "Fauré")
	f.addSong(album, "Song", "song")
	f.addSong(album, "Nobody", "nobody", "[traditional]=traditional")
	f.addSong(f.addAlbum("pop", "Pop"), "Requiem", "pop-requiem", "Pop Star=star") // nothing about it is classical

	asked := f.run()
	require.NotContains(t, asked, "composer star")
	require.NotContains(t, asked, "composer traditional")
	require.NotContains(t, asked, "catalogue singer 1")
	require.Equal(t, []string{
		`Pavane|Gabriel Fauré|pavane|-||[]|[]`,
		`Requiem|Gabriel Fauré|requiem|-||[]|[]`,
		`Jazz|Gabriel Fauré|pavane|-|arrangement|[]|[]`,
	}, f.songs())
	require.Empty(t, f.run())

	require.Equal(t, []string{"Gabriel Fauré|Fauré"}, f.rows(`SELECT composers.name, artists.name FROM composer_artists
		JOIN composers ON composers.id=composer_id JOIN artists ON artists.id=artist_id ORDER BY artist_id`))
}

// MusicBrainz doesn't link all recordings to a work
func TestWithoutWorks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.addComposer("bach", "Bach", yes, composition(piece, "one", "", 0))
	song := f.addSong(f.addAlbum("album", "Classical"), "a", "", "Bach=bach")
	f.exec(`DELETE FROM song_works WHERE track_id=?`, song)
	require.Equal(t, []string{"composer bach", "catalogue bach 1"}, f.run())
	require.Equal(t, []string{"Bach|one"}, f.rows(`SELECT composers.name, works.name FROM works JOIN composers ON composers.id=composer_id`))
}

func TestArtists(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.addComposer("mozart", "Mozart", yes, composition(piece, "requiem", "", 0), composition(piece, "sonata", "", 0))
	f.addComposer("chopin", "Fryderyk Chopin", yes, composition(piece, "nocturne", "", 0))
	f.composers["chopin-old"] = lastfm.ComposerInfo{Lookup: lastfm.Lookup{Current: "chopin"}, Named: lastfm.Named{Name: "Fryderyk Chopin"}, Classical: yes}
	album := f.addAlbum("album", "Classical")
	f.addSong(album, "a", "requiem", "Mozart=mozart", "Süßmayr")
	f.addSong(album, "b", "sonata", "W. A. Mozart")
	f.addSong(album, "c", "nocturne", "Fryderyk Chopin=chopin-old")
	f.addSong(album, "d", "nocturne", "Frédéric Chopin")
	f.addSong(album, "e", "nocturne", "Mozart / Chopin")
	f.addSong(album, "f", "sonata", "Mozart / Chopin")
	f.addSong(album, "g", "nocturne", "Anonymous")
	f.works["nocturne"] = lastfm.Compositions{Composer: lastfm.Composer{Named: lastfm.Named{MBID: "chopin"}}, Works: []lastfm.Composition{composition(piece, "nocturne", "", 0)}}
	f.run()
	require.Equal(t, []string{"Mozart|Mozart", "Mozart|W. A. Mozart", "Fryderyk Chopin|Fryderyk Chopin", "Fryderyk Chopin|Frédéric Chopin"},
		f.rows(`SELECT composers.name, artists.name FROM composer_artists JOIN composers ON composers.id=composer_id JOIN artists ON artists.id=artist_id ORDER BY artist_id`))
}

func TestHasName(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		artist, name, sortName string
		want                   bool
	}{
		{"Frédéric Chopin", "Fryderyk Chopin", "Chopin, Fryderyk", true},
		{"Fryderyk Chopin, Serge Gainsbourg", "Fryderyk Chopin", "Chopin, Fryderyk", true},
		{"Camille Saint-Saens", "Camille Saint‐Saëns", "Saint‐Saëns, Camille", true},
		{"Béla Bartók", "Bartók Béla", "Bartók, Béla", true},
		{"Tchaikovsky", "Пётр Ильич Чайковский", "Tchaikovsky, Pyotr Ilyich", true},
		{"П. И. Чайковский", "Пётр Ильич Чайковский", "Tchaikovsky, Pyotr Ilyich", true},
		{"Max Richter", "Max Richter", "", true},
		{"Anonymous", "Fryderyk Chopin", "Chopin, Fryderyk", false},
		{"Johann Mayer", "Johann Sebastian Bach", "Bach, Johann Sebastian", false},
	} {
		require.Equal(t, c.want, hasName(c.artist, c.name, c.sortName), c.artist)
	}
}

func TestWhoIsClassical(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, c := range []struct{ name, verdict string }{{"bach", yes}, {"richter", unsure}, {"eno", unsure}, {"star", no}} {
		f.addComposer(c.name, c.name, c.verdict, composition(piece, c.name+"-1", "", 0), composition(piece, c.name+"-2", "", 0))
	}
	f.addSong(f.addAlbum("a", "Modern Classical"), "Sleep", "richter-1", "richter=richter")
	ambient := f.addAlbum("b", "Ambient")
	f.addSong(ambient, "Music, op. 1", "eno-1", "eno=eno")
	f.addSong(ambient, "Cover of op. 2", "bach-1", "bach=bach")
	f.addSong(ambient, "Shooting, op. 3", "star-1", "star=star")
	// not in the tags
	f.addComposer("frahm", "frahm", unsure, composition(piece, "frahm-1", "", 0), composition(piece, "frahm-2", "", 0))
	f.works["frahm-1"] = lastfm.Compositions{Composer: lastfm.Composer{Named: lastfm.Named{MBID: "frahm"}}, Works: []lastfm.Composition{composition(piece, "frahm-1", "", 0)}}
	f.addSong(f.addAlbum("c", "Modern Classical"), "All", "frahm-1", "Nils")
	f.run()
	classical := func() []string { return f.rows(`SELECT name FROM composers WHERE classical ORDER BY name`) }
	require.Equal(t, []string{"bach", "frahm", "richter"}, classical())
	require.Equal(t, []string{"bach|2", "frahm|2", "richter|2"}, f.rows(`SELECT composers.name, count(*) FROM works JOIN composers ON composers.id=composer_id GROUP BY 1 ORDER BY 1`))

	// an admin knows better, in both directions. no scan changes that, or another answer of the shim
	id := func(name string) int {
		var id int
		require.NoError(t, f.db.QueryRow(`SELECT id FROM composers WHERE name=?`, name).Scan(&id))
		return id
	}
	require.NoError(t, f.SetManual(t.Context(), id("richter"), new(false)))
	require.NoError(t, f.SetManual(t.Context(), id("star"), new(true)))
	require.Equal(t, []string{"catalogue star 1"}, f.run())
	check := func() {
		require.Equal(t, []string{"bach", "frahm", "star"}, classical())
		require.Equal(t, []string{"bach|2", "frahm|2", "star|2"}, f.rows(`SELECT composers.name, count(*) FROM works JOIN composers ON composers.id=composer_id GROUP BY 1 ORDER BY 1`))
	}
	check()
	require.NoError(t, f.dbc.SetSetting(db.LastScanTime, "2"))
	f.makeDue()
	f.run()
	check()

	// leaving it to gonic again shows at once what it thinks, before there is another plan
	require.NoError(t, f.SetManual(t.Context(), id("richter"), nil))
	require.Contains(t, classical(), "richter")
	require.NoError(t, f.SetManual(t.Context(), id("richter"), new(false)))
	require.NoError(t, f.SetManual(t.Context(), id("star"), nil))
	require.NotContains(t, classical(), "star")
	require.NoError(t, f.SetManual(t.Context(), id("star"), new(true)))

	// it is remembered for when their music comes back
	f.exec(`DELETE FROM tracks`)
	require.NoError(t, f.dbc.SetSetting(db.LastScanTime, "3"))
	f.run()
	require.Equal(t, []string{"richter|0", "star|1"}, f.rows(`SELECT name, +manual FROM composers ORDER BY name`))

	require.NoError(t, f.SetManual(t.Context(), id("richter"), nil))
	f.run()
	require.Equal(t, []string{"star"}, f.rows(`SELECT name FROM composers`))
}

func TestRemove(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.addComposer("bach", "Bach", yes, composition(piece, "one", "", 0))
	f.addComposer("handel", "Händel", yes, composition(piece, "two", "", 0))
	first, second := f.addAlbum("first", "Classical"), f.addAlbum("second", "Classical")
	f.addSong(first, "a", "one", "Bach=bach")
	song := f.addSong(second, "b", "two", "Händel=handel")
	f.performers["album-second"] = lastfm.Performers{Recordings: []lastfm.Recording{{Named: lastfm.Named{MBID: "rec-two"}}}}
	f.run()
	require.Len(t, f.songs(), 2)

	// another work after the tags changed
	f.exec(`UPDATE song_works SET mbid='one' WHERE track_id=?`, song)
	require.Equal(t, `b|Bach|one|-||[]|[]`, f.songs()[1])

	f.exec(`DELETE FROM tracks WHERE id=?`, song)
	require.NoError(t, f.dbc.SetSetting(db.LastScanTime, "2"))
	require.Empty(t, f.run())
	require.Equal(t, []string{"Bach"}, f.rows(`SELECT name FROM composers`))
	require.Equal(t, []string{"one"}, f.rows(`SELECT mbid FROM works`))
	require.Empty(t, f.rows(`SELECT * FROM recordings`))
	require.Equal(t, []string{"catalogue|bach", "composer|bach", "incipits|bach", "release|album-first"}, f.rows(`SELECT kind, mbid FROM classical_lookups`))
}

func TestPerformers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.addComposer("bach", "Bach", yes, composition(piece, "one", "", 0))
	album := f.addAlbum("album", "Classical")
	f.addSong(album, "a", "one", "Bach=bach")
	f.performers["album-album"] = lastfm.Performers{Recordings: []lastfm.Recording{{
		Named: lastfm.Named{MBID: "rec-one"}, Begin: "1975-09-27", End: "1975-09-28", Place: "Berlin",
		Performers: []lastfm.Performer{
			{Named: lastfm.Named{MBID: "dam", Name: "José van Dam"}, SortName: "van Dam, José", Role: "voice", Plays: []string{"bass"}, Solo: true},
			{Named: lastfm.Named{MBID: "karajan", Name: "Herbert von Karajan"}, Credited: "Karajan", Role: "conductor"},
		},
	}}}
	f.run()
	require.Equal(t, []string{"album-album|rec-one|1975-09-27|1975-09-28|Berlin"}, f.rows(`SELECT * FROM recordings`))
	require.Equal(t, []string{
		`album-album|rec-one|0|dam|José van Dam|van Dam, José|voice|["bass"]|1`,
		`album-album|rec-one|1|karajan|Karajan||conductor|[]|0`,
	}, f.rows(`SELECT release, recording, position, mbid, name, sort_name, role, plays, +solo FROM recording_performers`))

	f.performers["album-album"] = lastfm.Performers{Recordings: []lastfm.Recording{{Named: lastfm.Named{MBID: "rec-one"}}}}
	f.makeDue()
	f.run()
	require.Empty(t, f.rows(`SELECT * FROM recording_performers`))
}

func TestIncipits(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	works := []lastfm.Composition{composition(piece, "one", "", 0), composition(piece, "two", "", 0), composition(piece, "three", "", 0)}
	f.addComposer("bach", "Bach", yes, works...)
	f.addSong(f.addAlbum("album", "Classical"), "a", "one", "Bach=bach")
	stored := func() []string {
		return f.rows(`SELECT mbid, incipits.status, format, notation, voice, +is_other, source, url, license FROM incipits JOIN works ON works.id=work_id ORDER BY work_id`)
	}
	one := lastfm.Incipit{MBID: "one", Status: statusOK, Format: "pae", Notation: "@data:4C", Voice: "vl 1", Of: "other", Source: "RISM", URL: "url", License: "CC BY"}
	f.incipits = lastfm.Incipits{Updated: 1, Incipits: []lastfm.Incipit{one, {MBID: "two", Status: "none"}}}
	f.run()
	require.Equal(t, []string{"one,two,three"}, f.askedIncipits)
	want := []string{"one|ok|pae|@data:4C|vl 1|1|RISM|url|CC BY", "two|none||||0|||"}
	require.Equal(t, want, stored())
	f.run()
	require.Empty(t, f.askedIncipits)

	// without the file of the shim, what there is stays
	known := f.incipits
	f.incipits = lastfm.Incipits{}
	f.makeDue()
	f.run()
	require.Len(t, f.askedIncipits, 1)
	require.Equal(t, want, stored())
	f.incipits = known
	f.incipits.Updated = 2
	f.incipits.Incipits[1] = lastfm.Incipit{MBID: "two", Status: statusOK, Format: "mei", Notation: "<mei/>", Source: "DCML"}
	f.makeDue()
	f.run()
	want[1] = "two|ok|mei|<mei/>||0|DCML||"
	require.Equal(t, want, stored())

	// new works are asked about right away, though the openings are the same
	c := f.catalogues["bach"]
	c.Works, c.Updated = append(works[1:], composition(piece, "four", "", 0)), c.Updated+1
	f.catalogues["bach"] = c
	f.incipits.Incipits = append(f.incipits.Incipits, lastfm.Incipit{MBID: "four", Status: "none"})
	f.exec(`UPDATE classical_lookups SET retry=0 WHERE kind=?`, askCatalogue)
	f.run()
	require.Equal(t, []string{"two,three,four"}, f.askedIncipits)
	require.Equal(t, []string{want[1], "four|none||||0|||"}, stored())

	// a composer with many works
	c.Works, c.Updated = nil, c.Updated+1
	for i := range 2*lastfm.MaxIncipits + 1 {
		c.Works = append(c.Works, composition(piece, fmt.Sprint(i), "", 0))
	}
	f.catalogues["bach"] = c
	f.makeDue()
	f.run()
	require.Len(t, f.askedIncipits, 3)
	f.makeDue()
	f.run()
	require.Len(t, f.askedIncipits, 1) // that's enough to see that nothing changed
}

func TestWaiting(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for i := range maxLoading + 2 {
		name := fmt.Sprint(i)
		f.addComposer(name, name, yes, composition(piece, name+"-1", "", 0))
		f.addSong(f.addAlbum(name, "Classical"), "a", name+"-1", name+"="+name)
	}
	loaded := f.catalogues["4"]
	for _, name := range []string{"2", "3", "4"} {
		f.catalogues[name] = lastfm.Compositions{Lookup: lastfm.Lookup{Status: statusWorking, RetryAfter: 30}}
	}

	// the newest first. and not all catalogues at once
	require.Equal(t, []string{"composer 4", "composer 3", "composer 2", "composer 1", "composer 0", "catalogue 4 1", "catalogue 3 1", "catalogue 2 1"}, f.run())
	until := f.rows(`SELECT retry-unixepoch()*1000 BETWEEN 25000 AND 31000 FROM classical_lookups WHERE status='working'`)
	require.Equal(t, []string{"1", "1", "1"}, until)
	f.exec(`UPDATE classical_lookups SET retry=0 WHERE mbid='4' AND kind='catalogue'`)
	f.catalogues["4"] = loaded
	require.Equal(t, []string{"catalogue 4 1", "catalogue 1 1", "catalogue 0 1", "release album-4", "release album-1", "release album-0"}, f.run())

	// also when they are asked for again after a failure
	for _, name := range []string{"2", "3"} {
		f.catalogues[name] = lastfm.Compositions{Lookup: lastfm.Lookup{Status: statusFailed}}
	}
	f.makeDue()
	f.run()
	f.exec(`UPDATE classical_lookups SET status='working', retry=retry+1e9 WHERE kind='catalogue' AND mbid IN ('0', '1', '4')`)
	f.exec(`UPDATE classical_lookups SET retry=0 WHERE status='failed'`)
	require.Empty(t, f.run())

	// not during a scan
	f.makeDue()
	f.scanning = true
	require.Empty(t, f.run())
}

func TestFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for i := range maxFailures + 1 {
		name := fmt.Sprint(i)
		f.addSong(f.addAlbum(name, "Classical"), "a", name+"-1", name+"="+name)
	}
	f.err = errors.New("no shim")
	require.Len(t, f.run(), maxFailures)
	require.NotNil(t, f.pausedUntil.Load())
	require.Empty(t, f.run())
	retries := func() []string {
		return f.rows(`SELECT DISTINCT failures, round((retry-unixepoch('subsec')*1000)/60000.0) FROM classical_lookups WHERE failures>0`)
	}
	require.Equal(t, []string{"1|1"}, retries())

	// the shim says when to come back
	f.err = nil
	f.pausedUntil.Store(nil)
	for i := range maxFailures + 1 {
		f.composers[fmt.Sprint(i)] = lastfm.ComposerInfo{Lookup: lastfm.Lookup{Status: statusFailed, RetryAfter: 600}}
	}
	f.makeDue()
	f.exec(`UPDATE classical_lookups SET failures=1`)
	f.run()
	require.Contains(t, retries(), "2|10")
}

func TestOriginalFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.addSong(f.addAlbum("album", "Classical"), "a", "nameless")
	f.works["nameless"] = lastfm.Compositions{Works: []lastfm.Composition{variant(composition(piece, "nameless", "", 0), "arrangement", "original")}}
	f.works["original"] = lastfm.Compositions{Lookup: lastfm.Lookup{Status: statusFailed, RetryAfter: 120}}
	require.Equal(t, []string{"work nameless", "work original"}, f.run())
	require.Equal(t, []string{"failed|2"}, f.rows(`SELECT status, round((retry-unixepoch('subsec')*1000)/60000.0) FROM classical_lookups`))
}

func TestLooksClassical(t *testing.T) {
	t.Parallel()
	for _, title := range []string{
		"Nocturne no. 2 in E‐flat major, op. 9 no. 2: Andante", "Goldberg-Variationen, BWV 988: Aria da capo", "Étude no. 20",
		"Winterreise, D. 911: XXIV. Der Leiermann", "Zlatý kolovrat, op. 109, B. 197", "Orchestersuite Nr. 3 D-Dur: II. Air",
		"Violinkonzert in e-Moll", "Fantasia in C minor", "Piano Concerto in F♯ minor", "Symphonie en ut majeur", "String Quartet, Hob. III:77",
		"Requiem, K. 626", "Requiem, KV 626", "Polonaise, op. posth.", "Jesu, BWV Anh. 113",
	} {
		require.True(t, looksClassical.MatchString(title), title)
	}
	for _, title := range []string{
		"Me and the Major", "A Minor Place", "s950tx16wasr10 (earth portal mix)", "M79", "B2b", "Bitter Sweet Symphony", "Anirog D9",
		"Exogenesis: Symphony, Part 3: Redemption", "We Major", "Stop 5", "Requiem for a Father", "Sarah Minor", "K.", "Top 10",
	} {
		require.False(t, looksClassical.MatchString(title), title)
	}
}

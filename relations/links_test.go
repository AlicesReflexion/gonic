package relations

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/lastfm"
)

// links returns all links by the titles of their songs, after an update
func (f *fixture) links() []string {
	f.t.Helper()
	require.NoError(f.t, f.updateLinks(f.t.Context()))
	res, err := f.db.Query(`SELECT a.tag_title, type, b.tag_title FROM song_links
		JOIN tracks a ON a.id=from_id JOIN tracks b ON b.id=to_id`)
	require.NoError(f.t, err)
	defer res.Close()
	ret := []string{}
	for res.Next() {
		var from, linkType, to string
		require.NoError(f.t, res.Scan(&from, &linkType, &to))
		ret = append(ret, fmt.Sprintf("%s %s %s", from, linkType, to))
	}
	require.NoError(f.t, res.Err())
	slices.Sort(ret)
	return ret
}

func related(relations ...lastfm.Relation) answer { return answer{relations: relations} }

func TestLinks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	require.NoError(t, f.Start())
	one, two := f.addAlbum("one"), f.addAlbum("two")
	old := f.addSong(one, "Old", "Sampled", "old")
	f.addSong(two, "New", "Sampler", "new")

	// both know about each other, and each source knows it
	f.answers["genius Sampler"] = related(
		lastfm.Relation{Type: "samples", Name: "sampled", Artist: "Old"},
		lastfm.Relation{Type: "samples", Name: "Not Here", Artist: "Old"},
		lastfm.Relation{Type: "something_new", Name: "sampled", Artist: "Old"})
	f.answers["musicbrainz Sampler"] = related(lastfm.Relation{Type: "samples", MBID: "old", Name: "Other Name", Artist: "Other"})
	f.answers["genius Sampled"] = related(
		lastfm.Relation{Type: "sampled_by", Name: "Sampler", Artist: "New", MBID: "another"},
		lastfm.Relation{Type: "remixed_by", Name: "Sampled (Remix)", Artist: "Someone"},
		lastfm.Relation{Type: "sampled_by", Name: "Sampled", Artist: "Old"})
	f.ask(Genius)
	f.ask(MusicBrainz)
	require.Equal(t, []string{"Sampler samples Sampled"}, f.links())

	// nothing is written if nothing changed
	var id, sameID int
	require.NoError(t, f.db.QueryRow(`SELECT id FROM song_links`).Scan(&id))
	f.links()
	require.NoError(t, f.db.QueryRow(`SELECT id FROM song_links`).Scan(&sameID))
	require.Equal(t, id, sameID)

	// songs that come later are linked without asking about the old ones again. and every copy counts
	f.addSong(two, "Someone", "Sampled (Remix)", "")
	f.addSong(two, "Old", "Not Here", "")
	f.addSong(two, "Old", "Sampled", "old")
	require.Equal(t, []string{
		"Sampled (Remix) remix_of Sampled", "Sampler samples Not Here", "Sampler samples Sampled", "Sampler samples Sampled",
	}, f.links())

	require.NoError(t, f.dbc.Delete(old).Error)
	require.Equal(t, []string{"Sampler samples Not Here", "Sampler samples Sampled"}, f.links())

	// a new answer that doesn't have it anymore
	f.answers = map[string]answer{}
	f.exec(`UPDATE song_lookups SET retry=1`)
	f.ask(Genius)
	require.Equal(t, []string{"Sampler samples Sampled"}, f.links())
}

func TestLinkAfterScan(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	require.NoError(t, f.Start())
	album := f.addAlbum("one")
	f.addSong(album, "New", "Sampler", "new")
	exact := f.addSong(album, "Old", "Exact", "old")
	f.addSong(album, "Old", "Sampled", "another")
	f.answers["genius Sampler"] = related(lastfm.Relation{Type: "samples", MBID: "old", Name: "Sampled", Artist: "Old"})
	f.ask(Genius)
	require.True(t, f.needsLinks())
	require.Equal(t, []string{"Sampler samples Exact"}, f.links())
	require.False(t, f.needsLinks())

	// nobody is asked about anything when a song is removed, but the next best one takes its place
	require.NoError(t, f.dbc.Delete(exact).Error)
	require.NoError(t, f.dbc.SetSetting(db.LastScanTime, "1"))
	require.True(t, f.needsLinks())
	require.Equal(t, []string{"Sampler samples Sampled"}, f.links())
	require.False(t, f.needsLinks())
}

func TestLinkWorks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	require.NoError(t, f.Start())
	album := f.addAlbum("one")
	performs := func(work string, cover bool) answer {
		return answer{works: []lastfm.Work{{MBID: work, Name: work, Cover: cover}}}
	}
	f.addSong(album, "Nine Inch Nails", "Hurt", "1")
	f.answers["musicbrainz Hurt"] = performs("hurt", false)
	f.addSong(album, "Johnny Cash", "Hurt (cover)", "2")
	f.answers["musicbrainz Hurt (cover)"] = performs("hurt", true)
	f.addSong(album, "Johnny Cash feat. Someone", "Hurt (live, not marked as a cover)", "3")
	f.answers["musicbrainz Hurt (live, not marked as a cover)"] = performs("hurt", false)
	f.addSong(album, "Someone Else", "Hurt (another cover)", "4")
	f.answers["musicbrainz Hurt (another cover)"] = performs("hurt", true)
	f.addSong(album, "Rapper", "Quote", "5")
	f.answers["musicbrainz Quote"] = related(
		lastfm.Relation{Type: "interpolates", Name: "Hurt", Work: "hurt"},
		lastfm.Relation{Type: "based_on", Name: "Hurt", Artist: "Nine Inch Nails", Work: "unknown"})
	f.ask(MusicBrainz)
	require.Equal(t, []string{
		"Hurt (another cover) cover_of Hurt",
		"Hurt (another cover) cover_of Hurt (live, not marked as a cover)",
		"Hurt (cover) cover_of Hurt",
		"Quote based_on Hurt",
		"Quote interpolates Hurt",
		"Quote interpolates Hurt (live, not marked as a cover)",
	}, f.links())
}

func TestFindByName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		artist, title               string // in the library
		relatedArtist, relatedTitle string
		found                       bool
	}{
		{"Beck", "Loser", "Beck", "Loser", true},
		{"Beck", "Loser", "Beck", "Loser (Remix)", false},
		{"Beck", "Loser", "Tribute Band", "Loser", false},
		{"JAY‐Z feat. Gloria Carter", "Smile", "JAŸ-Z", "SMILE", true},
		{"Stevie Wonder", "Love’s in Need", "Stevie Wonder", "Love's In Need", true},
		{"Pavement", "5-4=Unity", "Pavement", "5 - 4 = Unity", true},
		{"Grimes", "World Princess, part II", "Grimes", "World Princess, Pt. II", true},
		{"The Beatles", "Song", "Beatles", "Song", true},
		{"!!!", "Song", "!!!", "Song", true},
		{"!!!", "Song", "???", "Song", false},
		{"Headliner feat. Guest", "Intro", "Guest", "Intro", false},
		{"Headliner", "Intro", "Headliner feat. Guest", "Intro", true},
		{"Kanye West & JAY‐Z feat. Big Sean", "Song", "Kanye West, JAY-Z & Big Sean", "Song", true},
		{"Future Islands", "Intro", "Future", "Intro", false},
		{"Tyler, the Creator feat. Kali Uchis", "Song", "Tyler, The Creator", "Song", true},
		{"Lil Nas X feat. Billy Ray Cyrus", "Song", "Lil Nas X", "Song", true},
		{"Artist", "Song feat. Guest (Club Remix)", "Artist", "Song", false},
		{"Artist", "Song ft. Guest – Live", "Artist", "Song", false},
		{"Artist", "Song (feat. Guest) [2011 Remaster]", "Artist", "Song", true},
		{"Artist", "Song feat. Guest (Remastered 2011)", "Artist", "Song", true},
		{"Artist", "Song - Remastered", "Artist", "Song", true},
		{"Artist", "Left", "Artist", "Left ft. Guest", true},
		{"ヨルシカ", "が", "ヨルシカ", "か", false},
	} {
		m := newMatcher()
		m.addTrack(track{id: 1}, "Asker", "Asked")
		m.addTrack(track{id: 2}, tc.artist, tc.title)
		found := m.find(m.tracks[1], relation{name: tc.relatedTitle, artist: tc.relatedArtist})
		require.Equal(t, tc.found, len(found) > 0, "%+v", tc)
	}

	// the same credit is the better match
	m := newMatcher()
	m.addTrack(track{id: 1}, "Asker", "Asked")
	m.addTrack(track{id: 2}, "Future & Drake", "Intro")
	m.addTrack(track{id: 3}, "Future", "Intro")
	require.Equal(t, []*track{m.tracks[3]}, m.find(m.tracks[1], relation{name: "Intro", artist: "Future"}))
}

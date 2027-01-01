package library

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/db"
)

const (
	co = db.LibraryComposer
	pi = db.LibraryPiece
	pe = db.LibraryPerformance
)

func (f *fixture) addWork(mbid, kind, parent, name string, listed bool, piece, movement any, place string) int {
	f.t.Helper()
	f.exec(`INSERT INTO works (mbid, composer_id, kind, parent, variant, variant_of, listed, extra, name, note, english, part, numeral, set_name,
			key, nickname, tempo, opus, catalogue, numbers, form, type, scoring, status, arrangers, cocomposers, sources, place)
		VALUES (?, 1, ?, ?, '', '', ?, false, ?, '', '', '', '', '', '', '', '', '', '', '[]', '', '', '[]', '[]', '[]', '[]', '{}', ?)`,
		mbid, kind, parent, listed, name, place)
	f.exec(`UPDATE works SET piece_id=coalesce(?, id), movement_id=? WHERE mbid=?`, piece, movement, mbid)
	return f.id(`SELECT id FROM works WHERE mbid=?`, mbid)
}

func (f *fixture) row(kind db.LibraryKind, id int) map[string]any {
	f.t.Helper()
	table := f.tables[f.tableIndex(kind)]
	bodies, err := table.load(f.t.Context(), f.DB().DB.DB(), 0, []int{id})
	require.NoError(f.t, err)
	require.Contains(f.t, bodies, id)
	ret := map[string]any{}
	for i, cell := range bytes.Split(bodies[id], []byte{bodySep})[1:] {
		var v any
		require.NoError(f.t, json.Unmarshal(cell, &v))
		ret[table.columns[i].name] = v
	}
	return ret
}

func workID(id int) string { return fmt.Sprintf("wo-%d", id) }

func TestClassical(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	album, track := f.track(0, 0, 0)
	f.exec(`UPDATE albums SET tag_brainz_id='release' WHERE id=?`, album)
	f.exec(`UPDATE tracks SET tag_brainz_id='recording' WHERE id=?`, track)
	require.Empty(t, f.changes())

	// composers are only there if they are classical ones
	f.exec(`INSERT INTO composers (id, mbid, name, sort_name, born, died, verdict) VALUES (1, 'chopin', 'Chopin', '', '1810', '', 'unsure')`)
	require.Empty(t, f.changes())
	f.exec(`UPDATE composers SET classical=true`)
	require.Equal(t, []string{key(co, 0, 1)}, f.changes())

	// pieces are if they are listed, or someone plays them. movements aren't
	sonata := f.addWork("sonata", "piece", "", "Sonata", true, nil, nil, "[]")
	unlisted := f.addWork("unlisted", "piece", "", "Sonata, arranged", false, nil, nil, "[]")
	second := f.addWork("second", "movement", "sonata", "Sonata: II. Largo", false, sonata, nil, "[2]")
	first := f.addWork("first", "movement", "sonata", "Sonata: I. Allegro", false, sonata, nil, "[1]")
	f.exec(`UPDATE works SET movement_id=id WHERE kind='movement'`)
	require.Equal(t, []string{key(pi, 0, sonata)}, f.changes())
	require.Equal(t, false, f.row(pi, sonata)["inLibrary"])

	// a piece on the list can be in a collection that isn't
	set := f.addWork("set", "collection", "", "6 sonatas, arranged", false, nil, nil, "[]")
	f.exec(`UPDATE works SET parent='set' WHERE id=?`, sonata)
	require.ElementsMatch(t, []string{key(pi, 0, set), key(pi, 0, sonata)}, f.changes())
	require.Equal(t, workID(set), f.row(pi, sonata)["parentId"])

	f.exec(`INSERT INTO song_works (track_id, mbid, name, cover) VALUES (?, 'second', '', false), (?, 'first', '', false), (?, 'unlisted', '', false)`, track, track, track)
	require.ElementsMatch(t, []string{key(pe, 0, track), key(pi, 0, sonata), key(pi, 0, unlisted)}, f.changes())
	require.Equal(t, true, f.row(pi, sonata)["inLibrary"])

	f.exec(`UPDATE works SET piece_id=?, version='arrangement', arrangers='["Liszt"]' WHERE id=?`, sonata, unlisted)
	require.ElementsMatch(t, []string{key(pe, 0, track), "-" + key(pi, 0, unlisted)}, f.changes())
	part := func(movement, title any, place []any) map[string]any {
		return map[string]any{"piece": workID(sonata), "movement": movement, "numeral": nil, "title": title, "place": place, "within": []any{}, "version": nil, "performed": nil}
	}
	arranged := part(nil, nil, []any{})
	arranged["version"] = "arrangement"
	arranged["performed"] = map[string]any{"name": "Sonata, arranged", "note": nil, "arrangers": []any{"Liszt"}}
	require.Equal(t, []any{
		arranged,
		part(workID(first), "Sonata: I. Allegro", []any{1.}),
		part(workID(second), "Sonata: II. Largo", []any{2.}),
	}, f.row(pe, track)["pieces"])

	// a movement of a version can lack what sets it apart
	version := f.addWork("version", "piece", "", "Sonata, arranged", false, sonata, nil, "[]")
	f.addWork("version-1", "movement", "version", "Sonata, arranged: I. Allegro", false, sonata, nil, "[1]")
	other, otherTrack := f.track(1, 0, 0)
	require.NotEqual(t, album, other)
	f.exec(`INSERT INTO song_works (track_id, mbid, name, cover) VALUES (?, 'version-1', '', false)`, otherTrack)
	f.exec(`UPDATE works SET version='arrangement' WHERE mbid='version-1'`)
	f.changes()
	f.exec(`UPDATE works SET variant='arrangement', note='for orchestra', arrangers='["Ravel"]' WHERE id=?`, version)
	require.Contains(t, f.changes(), key(pe, 0, otherTrack))
	require.Equal(t, map[string]any{"name": "Sonata, arranged: I. Allegro", "note": "for orchestra", "arrangers": []any{"Ravel"}},
		f.row(pe, otherTrack)["pieces"].([]any)[0].(map[string]any)["performed"])
	f.exec(`DELETE FROM song_works WHERE track_id=?`, otherTrack)
	f.exec(`DELETE FROM works WHERE mbid LIKE 'version%'`)
	f.changes()

	// performers are artists of the library if they are in there
	f.exec(`INSERT INTO recordings (release, mbid, begin, end, place) VALUES ('release', 'recording', '1960', '1961-02', '')`)
	f.exec(`INSERT INTO recording_performers (release, recording, position, mbid, name, sort_name, role, plays, solo)
		VALUES ('release', 'recording', 0, 'pianist', 'Pianist', '', 'instrument', '["piano"]', false)`)
	require.Equal(t, []string{key(pe, 0, track)}, f.changes())
	performer := map[string]any{"role": "instrument", "artist": nil, "name": "Pianist", "plays": []any{"piano"}, "solo": false}
	performance := f.row(pe, track)
	require.Equal(t, []any{performer}, performance["performers"])
	require.Equal(t, "1960", performance["recordedFrom"])
	f.exec(`UPDATE artists SET music_brainz_id='pianist' WHERE id=1`)
	require.Equal(t, []string{key(pe, 0, track)}, f.changes())
	performer["artist"] = "ar-1"
	require.Equal(t, []any{performer}, f.row(pe, track)["performers"])

	data, err := f.Movements(t.Context(), workID(sonata))
	require.NoError(t, err)
	var movements struct {
		Tables struct{ Movements map[string][]any }
	}
	require.NoError(t, json.Unmarshal(data, &movements))
	require.Equal(t, []any{workID(first), workID(second)}, movements.Tables.Movements["id"])
	_, err = f.Movements(t.Context(), "wo-999")
	require.ErrorIs(t, err, ErrNotFound)

	f.exec(`DELETE FROM song_works`)
	require.ElementsMatch(t, []string{"-" + key(pe, 0, track), key(pi, 0, sonata)}, f.changes())
	f.exec(`DELETE FROM composers`)
	require.ElementsMatch(t, []string{"-" + key(co, 0, 1), "-" + key(pi, 0, sonata), "-" + key(pi, 0, set)}, f.changes())
}

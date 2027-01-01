package library

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.senan.xyz/gonic/db"
)

// isPerformed is whether a song performs this piece, or a part or another version of it
const isPerformed = `EXISTS (SELECT 1 FROM works w JOIN song_works s ON s.mbid=w.mbid WHERE w.piece_id=works.id)`

const byPlace = `w.place->>0, w.place->>1, w.place->>2, w.place->>3, w.id`

// songPieces calls movements what they are called in the version that is performed. what sets this version apart can
// be on the whole of it only
const songPieces = `(SELECT json_group_array(json_object(
		'piece', 'wo-'||w.piece_id,
		'movement', 'wo-'||m.id,
		'numeral', nullif(m.numeral, ''),
		'title', coalesce(nullif(m.part, ''), m.name),
		'place', json(w.place),
		'within', json(w.within),
		'version', nullif(w.version, ''),
		'performed', json(iif(w.version='', NULL, json_object(
			'name', w.name,
			'note', coalesce(nullif(w.note, ''), nullif(v.note, '')),
			'arrangers', json(iif(w.arrangers='[]', coalesce(v.arrangers, '[]'), w.arrangers)))))
	) ORDER BY w.piece_id, ` + byPlace + `)
	FROM song_works s JOIN works w ON w.mbid=s.mbid LEFT JOIN works m ON m.id=w.movement_id
		LEFT JOIN works v ON v.mbid=w.parent AND w.kind='movement' AND v.variant<>''
	WHERE s.track_id=tracks.id AND w.piece_id IS NOT NULL)`

const songPerformers = `(SELECT json_group_array(json_object(
		'role', p.role,
		'artist', (SELECT 'ar-'||id FROM artists WHERE music_brainz_id=p.mbid AND music_brainz_id<>''),
		'name', p.name,
		'plays', json(p.plays),
		'solo', json(iif(p.solo, 'true', 'false'))
	) ORDER BY p.position) FROM recording_performers p WHERE p.release=r.release AND p.recording=r.mbid)`

// classicalTables have what package classical found out
func classicalTables() []*table {
	// unknown values are empty in the database
	text := func(name, expr string) column { return column{name, `json_quote(nullif(` + expr + `, ''))`, nil} }
	other := func(name, mbid string) column { // another work
		return column{name, `json_quote((SELECT 'wo-'||o.id FROM works o WHERE o.mbid=works.` + mbid + `))`, nil}
	}

	return []*table{
		{
			kind: db.LibraryComposer, name: "composers", idPrefix: "co-", key: "composers.id",
			columns: []column{
				{"name", `json_quote(composers.name)`, nil},
				text("sortName", "composers.sort_name"),
				{"artists", `(SELECT json_group_array('ar-'||artist_id ORDER BY artist_id) FROM composer_artists WHERE composer_id=composers.id)`, nil},
				text("born", "composers.born"),
				text("died", "composers.died"),
				{"firstYear", `composers.begin_year`, nil},
				{"lastYear", `composers.end_year`, nil},
				{"periods", `composers.periods`, nil},
			},
			from:  `composers`,
			where: `composers.classical`,
		},
		{
			kind: db.LibraryPiece, name: "pieces", idPrefix: "wo-", key: "works.id",
			columns: []column{
				{"composerId", `json_quote('co-'||works.composer_id)`, nil},
				{"name", `json_quote(works.name)`, nil},
				text("nameEnglish", "works.english"),
				text("note", "works.note"),
				{"isCollection", `iif(works.kind='collection', 'true', 'false')`, nil},
				other("parentId", "parent"),
				{"position", `works.position`, nil},
				text("set", "works.set_name"),
				{"number", `works.number`, nil},
				text("key", "works.key"),
				text("nickname", "works.nickname"),
				text("opus", "works.opus"),
				text("catalogue", "works.catalogue"),
				{"numbers", `works.numbers`, nil},
				text("form", "works.form"),
				text("type", "works.type"),
				{"scoring", `works.scoring`, nil},
				{"firstYear", `works.begin_year`, nil},
				{"lastYear", `works.end_year`, nil},
				{"published", `works.published`, nil},
				{"premiered", `works.premiered`, nil},
				{"status", `works.status`, nil},
				text("version", "works.variant"),
				other("versionOf", "variant_of"),
				{"arrangers", `works.arrangers`, nil},
				{"coComposers", `works.cocomposers`, nil},
				{"inLibrary", `iif(` + isPerformed + `, 'true', 'false')`, nil},
				{"listed", `iif(works.listed, 'true', 'false')`, nil},
				{"sources", `works.sources`, nil},
			},
			from: `works`,
			// collections are only stored if there is a piece in them that someone can see
			where: `(works.listed AND works.kind<>'movement' OR works.kind='collection' OR ` + isPerformed + `)`,
		},
		{
			// rows belong to a song, but most songs have none
			kind: db.LibraryPerformance, name: "performances", idPrefix: "tr-", key: "tracks.id",
			columns: []column{
				{"pieces", songPieces, nil},
				{"performers", songPerformers, nil},
				text("recordedFrom", "r.begin"),
				text("recordedTo", "r.end"),
				text("recordedAt", "r.place"),
			},
			from: `tracks JOIN albums ON albums.id=tracks.album_id
				LEFT JOIN recordings r ON r.release=albums.tag_brainz_id AND r.mbid=tracks.tag_brainz_id`,
			where: `EXISTS (SELECT 1 FROM song_works s JOIN works w ON w.mbid=s.mbid WHERE s.track_id=tracks.id AND w.piece_id IS NOT NULL)`,
		},
	}
}

// movements are only there for one piece at a time
func movements() *table {
	return &table{
		name: "movements", idPrefix: "wo-", key: "works.id",
		columns: []column{
			{"parentId", `json_quote((SELECT 'wo-'||o.id FROM works o WHERE o.mbid=works.parent))`, nil},
			{"position", `works.position`, nil},
			{"numeral", `json_quote(nullif(works.numeral, ''))`, nil},
			{"title", `json_quote(coalesce(nullif(works.part, ''), works.name))`, nil},
			{"note", `json_quote(nullif(works.note, ''))`, nil},
			{"key", `json_quote(nullif(works.key, ''))`, nil},
			{"nickname", `json_quote(nullif(works.nickname, ''))`, nil},
			{"form", `json_quote(nullif(works.form, ''))`, nil},
			{"scoring", `works.scoring`, nil},
		},
		from:  `works`,
		where: `1`,
	}
}

// Movements returns the parts of a piece as JSON, as a table like those of File
func (l *Library) Movements(ctx context.Context, pieceID string) ([]byte, error) {
	key, err := parseWorkID(pieceID)
	if err != nil {
		return nil, err
	}
	tx, err := l.db.BeginTx(ctx, readOnly)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	keys, err := pieceWorks(ctx, tx, key)
	if err != nil {
		return nil, err
	}
	t := movements()
	bodies, err := t.load(ctx, tx, 0, keys)
	if err != nil {
		return nil, err
	}
	rows := newRows(t)
	for _, k := range keys {
		if k != key {
			rows.add(bodies[k])
		}
	}
	var data bytes.Buffer
	data.WriteString(`{"tables":{`)
	rows.writeTo(&data)
	data.WriteString(`}}`)
	return data.Bytes(), nil
}

// Incipit has the opening bars of a piece or movement. Status is "ok", "none" if there aren't any, or "unknown" if
// nobody looked for them yet
type Incipit struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Format   string `json:"format,omitempty"` // "pae" or "mei"
	Notation string `json:"notation,omitempty"`
	Voice    string `json:"voice,omitempty"`   // empty if it is the whole score
	IsOther  bool   `json:"isOther,omitempty"` // those of another version
	Source   string `json:"source,omitempty"`
	URL      string `json:"url,omitempty"`
	License  string `json:"license,omitempty"`
}

// Incipits returns the opening bars of a piece and its movements as JSON, in their order
func (l *Library) Incipits(ctx context.Context, pieceID string) ([]byte, error) {
	key, err := parseWorkID(pieceID)
	if err != nil {
		return nil, err
	}
	keys, err := pieceWorks(ctx, l.db, key)
	if err != nil {
		return nil, err
	}
	list, err := json.Marshal(keys)
	if err != nil {
		return nil, fmt.Errorf("encode keys: %w", err)
	}
	res, err := l.db.QueryContext(ctx, `SELECT 'wo-'||work.value, coalesce(status, 'unknown'), coalesce(format, ''), coalesce(notation, ''),
			coalesce(voice, ''), coalesce(is_other, false), coalesce(source, ''), coalesce(url, ''), coalesce(license, '')
		FROM json_each(?) work LEFT JOIN incipits ON work_id=work.value ORDER BY work.key`, string(list))
	if err != nil {
		return nil, fmt.Errorf("get incipits: %w", err)
	}
	defer res.Close()
	var ret struct {
		Incipits []Incipit `json:"incipits"`
	}
	for res.Next() {
		var i Incipit
		if err := res.Scan(&i.ID, &i.Status, &i.Format, &i.Notation, &i.Voice, &i.IsOther, &i.Source, &i.URL, &i.License); err != nil {
			return nil, fmt.Errorf("scan incipit: %w", err)
		}
		ret.Incipits = append(ret.Incipits, i)
	}
	if err := res.Err(); err != nil {
		return nil, err
	}
	return json.Marshal(ret)
}

// pieceWorks leaves out other versions, which can have the same piece_id
func pieceWorks(ctx context.Context, q querier, pieceKey int) ([]int, error) {
	res, err := q.QueryContext(ctx, `WITH RECURSIVE w (id, mbid, place) AS (
			SELECT id, mbid, place FROM works WHERE id=?1 UNION
			SELECT works.id, works.mbid, works.place FROM w JOIN works ON works.piece_id=?1 AND works.parent=w.mbid WHERE works.kind='movement'
		) SELECT id FROM w ORDER BY `+byPlace, pieceKey)
	if err != nil {
		return nil, fmt.Errorf("find movements: %w", err)
	}
	defer res.Close()
	var keys []int
	for res.Next() {
		var key int
		if err := res.Scan(&key); err != nil {
			return nil, fmt.Errorf("scan movement: %w", err)
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 && res.Err() == nil {
		return nil, ErrNotFound
	}
	return keys, res.Err()
}

// Description is what is known about a piece or movement from an article
type Description struct {
	MBID    string    // of the work
	Answer  []byte    // of the last time someone wanted to know, as JSON. nil if nobody did yet
	Updated time.Time // when that was
}

func (l *Library) Description(ctx context.Context, pieceID string) (*Description, error) {
	key, err := parseWorkID(pieceID)
	if err != nil {
		return nil, err
	}
	var d Description
	var updated int64
	err = l.db.QueryRowContext(ctx, `SELECT mbid, answer, coalesce(updated, 0) FROM works LEFT JOIN work_descriptions ON work_id=id WHERE id=?`, key).
		Scan(&d.MBID, &d.Answer, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	d.Updated = time.UnixMilli(updated)
	return &d, err
}

// StoreDescription stores an answer for Description
func (l *Library) StoreDescription(ctx context.Context, pieceID string, answer []byte) error {
	key, err := parseWorkID(pieceID)
	if err != nil {
		return err
	}
	_, err = l.db.ExecContext(ctx, `INSERT OR REPLACE INTO work_descriptions (work_id, updated, answer) VALUES (?, ?, ?)`, key, time.Now().UnixMilli(), string(answer))
	return err
}

func parseWorkID(id string) (int, error) {
	number, ok := strings.CutPrefix(id, "wo-")
	key, err := strconv.Atoi(number)
	if !ok || err != nil {
		return 0, ErrNotFound
	}
	return key, nil
}

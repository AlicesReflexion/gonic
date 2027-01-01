package db

import (
	"fmt"
	"strings"

	"github.com/jinzhu/gorm"
)

// migrateClassical adds what package classical finds out about compositions.
//
//   - classical_lookups: what the shim is asked about. kind is "composer", "catalogue" (all works of a
//     composer), "incipits" (the opening bars of these), "work" or "release" (who plays on it). album is the newest one in the library that it is
//     for, as new music goes first. retry is when to ask again in unix milliseconds. answer is the MBID
//     that MusicBrainz has for a composer now, or that of the composer of a work
//   - composers: verdict is what the shim says about whether they wrote classical music: yes, no or unsure.
//     automatic is what gonic makes of that, manual what an admin says, if anything. classical is what counts
//   - composer_artists: the artists that are this composer. more than one if tags spell the name differently
//   - works: collections, pieces and movements. those on the lists of classical composers, and those that a
//     song in the library performs. so song_works.mbid is the link between songs and works. extra is for works
//     that aren't in the catalogue of their composer. the columns from piece_id on are worked out from the
//     others, see package classical
//   - recordings, recording_performers: who plays, for releases with classical pieces. songs and albums have
//     their MBIDs, so they need no link
//
// lists are JSON, and values that aren't known are empty, or null for numbers
func migrateClassical(tx *gorm.DB, _ MigrationContext) error {
	stmts := []string{
		`CREATE TABLE classical_lookups (
			kind TEXT NOT NULL, mbid TEXT NOT NULL,
			album INTEGER NOT NULL,
			status TEXT NOT NULL DEFAULT 'new', failures INTEGER NOT NULL DEFAULT 0, retry INTEGER NOT NULL DEFAULT 0,
			answer TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (kind, mbid)
		) WITHOUT ROWID`,
		`CREATE TABLE composers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			mbid TEXT NOT NULL UNIQUE, name TEXT NOT NULL, sort_name TEXT NOT NULL,
			born TEXT NOT NULL, died TEXT NOT NULL,
			verdict TEXT NOT NULL, automatic BOOLEAN NOT NULL DEFAULT false, manual BOOLEAN, classical BOOLEAN NOT NULL DEFAULT false,
			begin_year INTEGER, end_year INTEGER, periods TEXT NOT NULL DEFAULT '[]'
		)`,
		`CREATE TABLE composer_artists (
			composer_id INTEGER NOT NULL REFERENCES composers(id) ON DELETE CASCADE,
			artist_id INTEGER NOT NULL REFERENCES artists(id) ON DELETE CASCADE,
			PRIMARY KEY (composer_id, artist_id)
		) WITHOUT ROWID`,
		`CREATE INDEX idx_composer_artists_artist_id ON composer_artists (artist_id)`,
		`CREATE TABLE works (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			mbid TEXT NOT NULL UNIQUE,
			composer_id INTEGER NOT NULL REFERENCES composers(id) ON DELETE CASCADE,
			kind TEXT NOT NULL, parent TEXT NOT NULL, position INTEGER,
			variant TEXT NOT NULL, variant_of TEXT NOT NULL,
			listed BOOLEAN NOT NULL, extra BOOLEAN NOT NULL,
			name TEXT NOT NULL, note TEXT NOT NULL, english TEXT NOT NULL,
			part TEXT NOT NULL, numeral TEXT NOT NULL, number INTEGER, set_name TEXT NOT NULL,
			key TEXT NOT NULL, nickname TEXT NOT NULL, tempo TEXT NOT NULL,
			opus TEXT NOT NULL, catalogue TEXT NOT NULL, numbers TEXT NOT NULL,
			form TEXT NOT NULL, type TEXT NOT NULL, scoring TEXT NOT NULL,
			begin_year INTEGER, end_year INTEGER, published INTEGER, premiered INTEGER,
			status TEXT NOT NULL, arrangers TEXT NOT NULL, cocomposers TEXT NOT NULL, sources TEXT NOT NULL,
			piece_id INTEGER, movement_id INTEGER, version TEXT NOT NULL DEFAULT '',
			place TEXT NOT NULL DEFAULT '[]', within TEXT NOT NULL DEFAULT '[]'
		)`,
		`CREATE INDEX idx_works_composer_id ON works (composer_id)`,
		`CREATE INDEX idx_works_piece_id ON works (piece_id)`,
		`CREATE INDEX idx_works_movement_id ON works (movement_id)`,
		`CREATE INDEX idx_works_parent ON works (parent) WHERE parent<>''`,
		`CREATE INDEX idx_works_variant_of ON works (variant_of) WHERE variant_of<>''`,
		`CREATE INDEX idx_song_works_mbid ON song_works (mbid)`,
		`CREATE TABLE recordings (
			release TEXT NOT NULL, mbid TEXT NOT NULL,
			begin TEXT NOT NULL, end TEXT NOT NULL, place TEXT NOT NULL,
			PRIMARY KEY (release, mbid)
		) WITHOUT ROWID`,
		`CREATE TABLE recording_performers (
			release TEXT NOT NULL, recording TEXT NOT NULL, position INTEGER NOT NULL,
			mbid TEXT NOT NULL, name TEXT NOT NULL, sort_name TEXT NOT NULL,
			role TEXT NOT NULL, plays TEXT NOT NULL, solo BOOLEAN NOT NULL,
			PRIMARY KEY (release, recording, position),
			FOREIGN KEY (release, recording) REFERENCES recordings(release, mbid) ON DELETE CASCADE
		) WITHOUT ROWID`,
		`CREATE INDEX idx_recording_performers_mbid ON recording_performers (mbid)`,
	}
	for _, stmt := range append(stmts, classicalTriggers()...) {
		if err := tx.Exec(stmt).Error; err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

// migrateIncipits adds the opening bars of works. status is "ok", or "none" if there aren't any. works without a
// row are those that nobody looked at yet. is_other is for the opening bars of another version of the work
func migrateIncipits(tx *gorm.DB, _ MigrationContext) error {
	return tx.Exec(`CREATE TABLE incipits (
		work_id INTEGER PRIMARY KEY REFERENCES works(id) ON DELETE CASCADE,
		status TEXT NOT NULL, format TEXT NOT NULL, notation TEXT NOT NULL, voice TEXT NOT NULL, is_other BOOLEAN NOT NULL,
		source TEXT NOT NULL, url TEXT NOT NULL, license TEXT NOT NULL
	)`).Error
}

// migrateWorkDescriptions adds what getPieceDescription answered, as JSON. updated is when, in unix milliseconds
func migrateWorkDescriptions(tx *gorm.DB, _ MigrationContext) error {
	return tx.Exec(`CREATE TABLE work_descriptions (
		work_id INTEGER PRIMARY KEY REFERENCES works(id) ON DELETE CASCADE,
		updated INTEGER NOT NULL, answer TEXT NOT NULL
	)`).Error
}

// classicalTriggers note changes for package library, see migrateLibraryChanges
func classicalTriggers() []string {
	// a trigger says what to mark for a row, which is NEW or OLD
	mark := func(kind LibraryKind, id, from string) func(row string) string {
		return func(row string) string {
			return strings.ReplaceAll(fmt.Sprintf(`INSERT INTO library_dirty SELECT DISTINCT %d, 0, %s FROM %s ON CONFLICT DO NOTHING; `, kind, id, from), "ROW.", row+".")
		}
	}
	var ret []string
	for _, t := range []struct {
		table string
		marks []func(row string) string
	}{
		{"composers", []func(string) string{mark(LibraryComposer, "ROW.id", "(SELECT 1) WHERE true")}},
		{"composer_artists", []func(string) string{mark(LibraryComposer, "ROW.composer_id", "(SELECT 1) WHERE true")}},
		{"works", []func(string) string{
			mark(LibraryPiece, "ROW.id", "(SELECT 1) WHERE ROW.kind<>'movement'"),
			mark(LibraryPiece, "ROW.piece_id", "song_works s WHERE s.mbid=ROW.mbid AND ROW.piece_id IS NOT NULL"),
			mark(LibraryPerformance, "s.track_id", "song_works s WHERE s.mbid=ROW.mbid"),
			mark(LibraryPerformance, "s.track_id", "works w JOIN song_works s ON s.mbid=w.mbid WHERE w.movement_id=ROW.id"),
			mark(LibraryPerformance, "s.track_id", "works w JOIN song_works s ON s.mbid=w.mbid WHERE w.parent=ROW.mbid AND w.parent<>'' AND w.version<>''"),
		}},
		{"song_works", []func(string) string{
			mark(LibraryPerformance, "ROW.track_id", "(SELECT 1) WHERE true"),
			mark(LibraryPiece, "w.piece_id", "works w WHERE w.mbid=ROW.mbid AND w.piece_id IS NOT NULL"),
		}},
		// performers are only written along with their recording
		{"recordings", []func(string) string{mark(LibraryPerformance, "t.id", "tracks t WHERE t.tag_brainz_id=ROW.mbid")}},
	} {
		var old, now string
		for _, mark := range t.marks {
			old, now = old+mark("OLD"), now+mark("NEW")
		}
		for event, marks := range map[string]string{"insert": now, "update": old + now, "delete": old} {
			ret = append(ret, fmt.Sprintf(`CREATE TRIGGER library_%[1]s_%[2]s AFTER %[2]s ON %[1]s BEGIN %[3]s END`, t.table, event, marks))
		}
	}

	// performers are shown as an artist of the library if they are one
	performer := mark(LibraryPerformance, "t.id", `recording_performers p JOIN tracks t ON t.tag_brainz_id=p.recording
		WHERE p.mbid=ROW.music_brainz_id AND ROW.music_brainz_id<>''`)
	return append(ret,
		`CREATE TRIGGER library_performers_insert AFTER INSERT ON artists BEGIN `+performer("NEW")+`END`,
		`CREATE TRIGGER library_performers_update AFTER UPDATE OF music_brainz_id ON artists
			WHEN OLD.music_brainz_id<>NEW.music_brainz_id BEGIN `+performer("OLD")+performer("NEW")+`END`,
		`CREATE TRIGGER library_performers_delete AFTER DELETE ON artists BEGIN `+performer("OLD")+`END`,
		// songs find their recordings by these MBIDs
		fmt.Sprintf(`CREATE TRIGGER library_tracks_recording AFTER UPDATE OF tag_brainz_id, album_id ON tracks
			WHEN (OLD.tag_brainz_id, OLD.album_id) IS NOT (NEW.tag_brainz_id, NEW.album_id) BEGIN
			INSERT INTO library_dirty VALUES (%d, 0, NEW.id) ON CONFLICT DO NOTHING; END`, LibraryPerformance),
		fmt.Sprintf(`CREATE TRIGGER library_albums_release AFTER UPDATE OF tag_brainz_id ON albums
			WHEN OLD.tag_brainz_id IS NOT NEW.tag_brainz_id BEGIN
			INSERT INTO library_dirty SELECT %d, 0, id FROM tracks WHERE album_id=NEW.id ON CONFLICT DO NOTHING; END`, LibraryPerformance),
	)
}

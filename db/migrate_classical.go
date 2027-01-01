package db

import (
	"fmt"

	"github.com/jinzhu/gorm"
)

// migrateClassical adds what package classical finds out about compositions.
//
//   - classical_lookups: what the shim is asked about. kind is "composer", "catalogue" (all works of a
//     composer), "work" or "release" (who plays on it). album is the newest one in the library that it is
//     for, as new music goes first. retry is when to ask again in unix milliseconds. answer is the MBID
//     that MusicBrainz has for a composer now, or that of the composer of a work
//   - composers: verdict is what the shim says about whether they wrote classical music: yes, no or unsure.
//     manual is what an admin says, if anything. classical is what counts. updated is when their works last
//     changed here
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
	for _, stmt := range []string{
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
			verdict TEXT NOT NULL, manual BOOLEAN, classical BOOLEAN NOT NULL DEFAULT false,
			begin_year INTEGER, end_year INTEGER, periods TEXT NOT NULL DEFAULT '[]',
			updated INTEGER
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
		`CREATE INDEX idx_works_variant_of ON works (variant_of) WHERE variant_of<>''`,
		`CREATE INDEX idx_song_works_mbid ON song_works (mbid)`,
		`CREATE INDEX idx_artists_music_brainz_id ON artists (music_brainz_id)`,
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
	} {
		if err := tx.Exec(stmt).Error; err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

package db

import (
	"fmt"

	"github.com/jinzhu/gorm"
)

// migrateSongRelations adds what package relations finds out about songs.
//
//   - song_lookups: which songs a source was asked about. retry is when to ask again in unix
//     milliseconds, or null if there is no need to
//   - song_relations: the answers, as they came. the related song is often not in the library
//   - song_works: the compositions that a song performs
//   - song_links: the relations between songs that are both in the library. made from all of the above,
//     so it can always be made again
func migrateSongRelations(tx *gorm.DB, _ MigrationContext) error {
	const markDirty = `INSERT INTO library_dirty VALUES (%d, 0, %s.id) ON CONFLICT DO NOTHING;`
	for _, stmt := range []string{
		`CREATE TABLE song_lookups (
			source TEXT NOT NULL,
			track_id INTEGER NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
			status TEXT NOT NULL, failures INTEGER NOT NULL DEFAULT 0, retry INTEGER,
			PRIMARY KEY (source, track_id)
		) WITHOUT ROWID`,
		`CREATE INDEX idx_song_lookups_track_id ON song_lookups (track_id)`,
		`CREATE INDEX idx_song_lookups_retry ON song_lookups (source, retry) WHERE retry IS NOT NULL`,
		`CREATE TABLE song_relations (
			track_id INTEGER NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
			source TEXT NOT NULL, type TEXT NOT NULL,
			name TEXT NOT NULL, artist TEXT NOT NULL, mbid TEXT NOT NULL, work TEXT NOT NULL
		)`,
		`CREATE INDEX idx_song_relations_track_id ON song_relations (track_id)`,
		`CREATE TABLE song_works (
			track_id INTEGER NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
			mbid TEXT NOT NULL, name TEXT NOT NULL, cover BOOLEAN NOT NULL,
			PRIMARY KEY (track_id, mbid)
		) WITHOUT ROWID`,
		`CREATE TABLE song_links (
			id INTEGER PRIMARY KEY,
			from_id INTEGER NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
			to_id INTEGER NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
			type TEXT NOT NULL,
			UNIQUE (from_id, to_id, type)
		)`,
		`CREATE INDEX idx_song_links_to_id ON song_links (to_id)`,
		// these tags are what the sources are asked with. the old answers stay until there are new ones
		`CREATE TRIGGER song_lookups_retag AFTER UPDATE OF tag_title, tag_track_artist, tag_brainz_id ON tracks
			WHEN (coalesce(OLD.tag_title, ''), coalesce(OLD.tag_track_artist, ''), coalesce(OLD.tag_brainz_id, ''))
				<> (coalesce(NEW.tag_title, ''), coalesce(NEW.tag_track_artist, ''), coalesce(NEW.tag_brainz_id, ''))
			BEGIN UPDATE song_lookups SET failures=0, retry=0 WHERE track_id=NEW.id; END`,
		// for package library, see migrateLibraryChanges. links are never updated
		`CREATE TRIGGER library_song_links_insert AFTER INSERT ON song_links BEGIN ` + fmt.Sprintf(markDirty, LibraryRelation, "NEW") + ` END`,
		`CREATE TRIGGER library_song_links_delete AFTER DELETE ON song_links BEGIN ` + fmt.Sprintf(markDirty, LibraryRelation, "OLD") + ` END`,
	} {
		if err := tx.Exec(stmt).Error; err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

package db

import (
	"fmt"

	"github.com/jinzhu/gorm"
)

// migrateLibraryActions adds what is needed to take stars, ratings and plays from clients that may
// send them late, or twice.
//
//   - library_messages: IDs of the messages that were done already
//   - scrobble_queue: plays that a service like Last.fm wasn't told about yet. AUTOINCREMENT keeps a new
//     one from getting the ID of one that is just being sent, and deleted after that
func migrateLibraryActions(tx *gorm.DB, _ MigrationContext) error {
	for _, stmt := range []string{
		`CREATE TABLE library_messages (
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, id TEXT NOT NULL,
			created INTEGER NOT NULL,
			PRIMARY KEY (user_id, id)
		) WITHOUT ROWID`,
		`CREATE TABLE scrobble_queue (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			service TEXT NOT NULL, track TEXT NOT NULL, time INTEGER NOT NULL, submission BOOLEAN NOT NULL,
			created INTEGER NOT NULL, failures INTEGER NOT NULL DEFAULT 0, retry INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX idx_scrobble_queue_user_id ON scrobble_queue (user_id)`,
	} {
		if err := tx.Exec(stmt).Error; err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

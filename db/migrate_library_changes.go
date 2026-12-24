package db

import (
	"fmt"
	"strings"

	"github.com/jinzhu/gorm"
)

// LibraryKind is a kind of row that package library sends to clients. the values are stored in the
// library_* tables and in triggers, so they can't change.
type LibraryKind int

const (
	LibraryAlbum LibraryKind = iota + 1
	LibraryArtist
	LibrarySong
	LibraryGenre
	LibraryUserAlbum
	LibraryUserArtist
	LibraryUserSong
)

// migrateLibraryChanges adds the tables behind package library.
//
//   - library_dirty: rows that something wrote to since the last sync. filled by triggers, so that
//     it doesn't matter who made the change. written to doesn't mean changed, a scan often writes
//     back what was there already
//   - library_rows: every row as of the last sync, with the revision that last changed it. body is
//     what clients get, or null once the row is removed
//   - library_state: the last revision given out
//   - library_generations: which revisions were given out by which run of the server
func migrateLibraryChanges(tx *gorm.DB, _ MigrationContext) error {
	stmts := []string{
		`CREATE TABLE library_dirty (
			kind INTEGER NOT NULL, user_id INTEGER NOT NULL, id INTEGER NOT NULL,
			PRIMARY KEY (kind, user_id, id)
		) WITHOUT ROWID`,
		`CREATE TABLE library_rows (
			kind INTEGER NOT NULL, user_id INTEGER NOT NULL, id INTEGER NOT NULL,
			revision INTEGER NOT NULL, body BLOB,
			PRIMARY KEY (kind, user_id, id)
		) WITHOUT ROWID`,
		`CREATE UNIQUE INDEX idx_library_rows_revision ON library_rows (revision)`,
		`CREATE TABLE library_state (revision INTEGER NOT NULL)`,
		`INSERT INTO library_state VALUES (0)`,
		`CREATE TABLE library_generations (id TEXT PRIMARY KEY, revision INTEGER NOT NULL)`,
	}

	type mark struct {
		kind LibraryKind
		user string // column with the user id, for data that belongs to a user
		id   string
	}
	for _, t := range []struct {
		table    string
		updateOf string // only updates of this column matter
		marks    []mark
	}{
		{"albums", "", []mark{{LibraryAlbum, "", "id"}}},
		{"album_credits", "", []mark{{LibraryAlbum, "", "album_id"}, {LibraryArtist, "", "artist_id"}}},
		{"album_genres", "", []mark{{LibraryAlbum, "", "album_id"}, {LibraryGenre, "", "genre_id"}}},
		{"album_labels", "", []mark{{LibraryAlbum, "", "album_id"}}},
		{"album_disc_titles", "", []mark{{LibraryAlbum, "", "album_id"}}},
		{"album_infos", "last_fm_genres", []mark{{LibraryAlbum, "", "id"}}},
		{"artists", "", []mark{{LibraryArtist, "", "id"}}},
		{"artist_infos", "image_url", []mark{{LibraryArtist, "", "id"}}},
		{"tracks", "", []mark{{LibrarySong, "", "id"}, {LibraryAlbum, "", "album_id"}}},
		{"track_credits", "", []mark{{LibrarySong, "", "track_id"}, {LibraryArtist, "", "artist_id"}}},
		{"track_genres", "", []mark{{LibrarySong, "", "track_id"}, {LibraryGenre, "", "genre_id"}}},
		{"genres", "", []mark{{LibraryGenre, "", "id"}}},
		{"album_stars", "", []mark{{LibraryUserAlbum, "user_id", "album_id"}}},
		{"album_ratings", "", []mark{{LibraryUserAlbum, "user_id", "album_id"}}},
		{"artist_stars", "", []mark{{LibraryUserArtist, "user_id", "artist_id"}}},
		{"artist_ratings", "", []mark{{LibraryUserArtist, "user_id", "artist_id"}}},
		{"track_stars", "", []mark{{LibraryUserSong, "user_id", "track_id"}}},
		{"track_ratings", "", []mark{{LibraryUserSong, "user_id", "track_id"}}},
		{"track_plays", "", []mark{{LibraryUserSong, "user_id", "track_id"}}},
	} {
		var inserted, deleted, moved strings.Builder
		for _, m := range t.marks {
			user := func(row string) string {
				if m.user == "" {
					return "0"
				}
				return row + "." + m.user
			}
			inserted.WriteString(markLibraryDirty(m.kind, user("NEW"), "NEW."+m.id, ""))
			deleted.WriteString(markLibraryDirty(m.kind, user("OLD"), "OLD."+m.id, ""))
			moved.WriteString(markLibraryDirty(m.kind, user("OLD"), "OLD."+m.id,
				fmt.Sprintf("(%s, OLD.%s) IS NOT (%s, NEW.%s)", user("OLD"), m.id, user("NEW"), m.id)))

			// everything that exists already is new to the first sync
			from := user(t.table)
			stmts = append(stmts, fmt.Sprintf(
				`INSERT OR IGNORE INTO library_dirty SELECT %d, %s, %s FROM %s`, m.kind, from, m.id, t.table))
		}
		update := "UPDATE"
		if t.updateOf != "" {
			update = "UPDATE OF " + t.updateOf
		}
		for _, trigger := range []struct{ name, event, body string }{
			{"insert", "INSERT", inserted.String()},
			{"update", update, inserted.String() + moved.String()},
			{"delete", "DELETE", deleted.String()},
		} {
			stmts = append(stmts, fmt.Sprintf(`CREATE TRIGGER library_%s_%s AFTER %s ON %s BEGIN %s END`,
				t.table, trigger.name, trigger.event, t.table, trigger.body))
		}
	}

	// albums and songs carry the names of their genres
	stmts = append(stmts, fmt.Sprintf(`
		CREATE TRIGGER library_genres_rename AFTER UPDATE OF name ON genres WHEN OLD.name IS NOT NEW.name BEGIN
			INSERT INTO library_dirty SELECT %[1]d, 0, album_id FROM album_genres WHERE genre_id=NEW.id
				AND NOT EXISTS (SELECT 1 FROM library_dirty WHERE kind=%[1]d AND user_id=0 AND id=album_id);
			INSERT INTO library_dirty SELECT %[2]d, 0, track_id FROM track_genres WHERE genre_id=NEW.id
				AND NOT EXISTS (SELECT 1 FROM library_dirty WHERE kind=%[2]d AND user_id=0 AND id=track_id);
		END`, LibraryAlbum, LibrarySong))

	for _, stmt := range stmts {
		if err := tx.Exec(stmt).Error; err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

// markLibraryDirty can't use INSERT OR IGNORE. inside a trigger, the conflict clause of the
// statement that fired it wins, and that is ABORT for ON CONFLICT DO UPDATE
func markLibraryDirty(kind LibraryKind, user, id, where string) string {
	if where != "" {
		where = " AND " + where
	}
	return fmt.Sprintf(`INSERT INTO library_dirty SELECT %d, %s, %s
		WHERE NOT EXISTS (SELECT 1 FROM library_dirty WHERE kind=%d AND user_id=%s AND id=%s)%s;`,
		kind, user, id, kind, user, id, where)
}

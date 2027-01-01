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
	LibraryRelation
	LibraryComposer
	LibraryPiece
	LibraryPerformance // with the ID of its song
)

// migrateLibraryChanges adds the tables behind package library.
//
//   - library_dirty: rows that something wrote to since the last sync. filled by triggers, so that
//     it doesn't matter who made the change. written to doesn't mean changed, a scan often writes
//     back what was there already. the one gap is REPLACE with a row that belongs to something else
//     than the one it deletes, as that fires no trigger. nothing here does that
//   - library_rows: every row as of the last sync, with the revision that last changed it. body is
//     what clients get, or null once the row is removed
//   - library_state: the last revision given out, and what decides how rows look
//   - library_generations: which revisions were given out by which run of the server. revision is the
//     last one before it started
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
		`CREATE INDEX idx_library_rows_removed ON library_rows (revision) WHERE body IS NULL`,
		`CREATE TABLE library_state (revision INTEGER NOT NULL, format TEXT NOT NULL)`,
		`INSERT INTO library_state VALUES (0, '')`,
		`CREATE TABLE library_generations (number INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, revision INTEGER NOT NULL)`,
	}

	type mark struct {
		kind LibraryKind
		user string // column with the user id, for data that belongs to a user
		id   string
	}
	for _, t := range []struct {
		table    string
		updateOf string // only updates that change this column matter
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
		// not INSERT OR IGNORE. inside a trigger, the OR clause of the statement that fired it wins,
		// and that is ABORT for upserts
		var inserted, deleted, moved strings.Builder
		for _, m := range t.marks {
			user := func(row string) string {
				if m.user == "" {
					return "0"
				}
				return row + "." + m.user
			}
			fmt.Fprintf(&inserted, `INSERT INTO library_dirty VALUES (%d, %s, NEW.%s) ON CONFLICT DO NOTHING; `, m.kind, user("NEW"), m.id)
			fmt.Fprintf(&deleted, `INSERT INTO library_dirty VALUES (%d, %s, OLD.%s) ON CONFLICT DO NOTHING; `, m.kind, user("OLD"), m.id)
			fmt.Fprintf(&moved, `INSERT INTO library_dirty SELECT %d, %[2]s, OLD.%[3]s
				WHERE (%[2]s, OLD.%[3]s) IS NOT (%[4]s, NEW.%[3]s) ON CONFLICT DO NOTHING; `, m.kind, user("OLD"), m.id, user("NEW"))

			// everything that exists already is new to the first sync
			from := user(t.table)
			stmts = append(stmts, fmt.Sprintf(
				`INSERT OR IGNORE INTO library_dirty SELECT %d, %s, %s FROM %s`, m.kind, from, m.id, t.table))
		}
		update, when := "UPDATE", ""
		if t.updateOf != "" {
			update, when = "UPDATE OF id, "+t.updateOf, fmt.Sprintf("WHEN (OLD.id, OLD.%[1]s) IS NOT (NEW.id, NEW.%[1]s)", t.updateOf)
		}
		for _, trigger := range []struct{ name, event, when, body string }{
			{"insert", "INSERT", "", inserted.String()},
			{"update", update, when, inserted.String() + moved.String()},
			{"delete", "DELETE", "", deleted.String()},
		} {
			stmts = append(stmts, fmt.Sprintf(`CREATE TRIGGER library_%s_%s AFTER %s ON %s %s BEGIN %s END`,
				t.table, trigger.name, trigger.event, t.table, trigger.when, trigger.body))
		}
	}

	stmts = append(stmts,
		// albums and songs carry the names of their genres
		fmt.Sprintf(`CREATE TRIGGER library_genres_rename AFTER UPDATE OF name ON genres WHEN OLD.name IS NOT NEW.name BEGIN
			INSERT INTO library_dirty SELECT %d, 0, album_id FROM album_genres WHERE genre_id=NEW.id ON CONFLICT DO NOTHING;
			INSERT INTO library_dirty SELECT %d, 0, track_id FROM track_genres WHERE genre_id=NEW.id ON CONFLICT DO NOTHING;
		END`, LibraryAlbum, LibrarySong),
		// artists without a picture have the cover of their newest album. see spec.ArtistCoverAlbumID
		fmt.Sprintf(`CREATE TRIGGER library_albums_cover AFTER UPDATE OF cover, tag_year ON albums
			WHEN (OLD.cover, OLD.tag_year) IS NOT (NEW.cover, NEW.tag_year) BEGIN
			INSERT INTO library_dirty SELECT %[1]d, 0, artist_id FROM album_credits WHERE album_id=NEW.id ON CONFLICT DO NOTHING;
			INSERT INTO library_dirty SELECT %[1]d, 0, artist_id FROM tracks JOIN track_credits ON track_credits.track_id=tracks.id
				WHERE tracks.album_id=NEW.id ON CONFLICT DO NOTHING;
		END`, LibraryArtist),
		fmt.Sprintf(`CREATE TRIGGER library_tracks_move AFTER UPDATE OF album_id ON tracks WHEN OLD.album_id IS NOT NEW.album_id BEGIN
			INSERT INTO library_dirty SELECT %d, 0, artist_id FROM track_credits WHERE track_id=NEW.id ON CONFLICT DO NOTHING;
		END`, LibraryArtist),
	)

	for _, stmt := range stmts {
		if err := tx.Exec(stmt).Error; err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

// Package library keeps track of what changes in the library and in what belongs to its users, so
// that a client can hold a copy of it and only ask for the changes.
//
// Triggers note which rows something wrote to, see migrateLibraryChanges in package db. Sync then
// compares these rows, as clients see them, with what they were before. Every row that really changed
// is stored with the next revision. Clients only get what is stored, so revisions always say exactly
// what a client has. As a row only has its last revision, there is no log that grows.
package library

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"go.senan.xyz/gonic/db"
)

// syncChunk is how many rows Sync looks at in one transaction. others can't write meanwhile
const syncChunk = 500

// MusicFolder is one of the directories with music. albums refer to it by its index
type MusicFolder struct {
	Name, Path string
}

type Library struct {
	db     *sql.DB
	tables []*table

	syncMu sync.Mutex
}

func New(dbc *db.DB, musicFolders []MusicFolder) *Library {
	return &Library{
		db:     dbc.DB.DB(),
		tables: newTables(musicFolders),
	}
}

// Sync gives a revision to everything that changed since the last call
func (l *Library) Sync(ctx context.Context) error {
	l.syncMu.Lock()
	defer l.syncMu.Unlock()

	for {
		// don't write when there is nothing to do. that would count as a change to the database, and
		// have us called again
		var dirty bool
		if err := l.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM library_dirty)`).Scan(&dirty); err != nil {
			return fmt.Errorf("check for changes: %w", err)
		}
		if !dirty {
			return nil
		}
		if err := l.syncSome(ctx); err != nil {
			return err
		}
	}
}

func (l *Library) syncSome(ctx context.Context) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// start with a write. a transaction that starts with a read fails if someone else writes before
	// it does, while this one waits for its turn
	if _, err := tx.ExecContext(ctx, `UPDATE library_state SET revision=revision`); err != nil {
		return fmt.Errorf("lock: %w", err)
	}
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM library_state`).Scan(&revision); err != nil {
		return fmt.Errorf("get revision: %w", err)
	}

	dirty, err := queryRowKeys(ctx, tx, `SELECT kind, user_id, id FROM library_dirty ORDER BY kind, user_id, id LIMIT ?`, syncChunk)
	if err != nil {
		return fmt.Errorf("get dirty rows: %w", err)
	}
	for _, group := range groupRowKeys(dirty) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM library_dirty
			WHERE kind=? AND user_id=? AND id IN (SELECT value FROM json_each(?))`, group.kind, group.userID, jsonList(group.ids)); err != nil {
			return fmt.Errorf("delete dirty rows: %w", err)
		}
		if revision, err = l.syncGroup(ctx, tx, group, revision); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx, `UPDATE library_state SET revision=?`, revision); err != nil {
		return fmt.Errorf("set revision: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// syncGroup returns the last revision it gave out
func (l *Library) syncGroup(ctx context.Context, tx *sql.Tx, group rowKeys, revision int64) (int64, error) {
	before, err := queryBodies(ctx, tx, group)
	if err != nil {
		return 0, fmt.Errorf("get rows: %w", err)
	}
	now, err := l.table(group.kind).load(ctx, tx, group.userID, group.ids)
	if err != nil {
		return 0, err
	}

	var changed []int
	for _, id := range group.ids {
		// rows that don't exist have no body
		if bytes.Equal(before[id], now[id]) {
			continue
		}
		changed = append(changed, id)
		revision++
		if _, err := tx.ExecContext(ctx, `INSERT INTO library_rows (kind, user_id, id, revision, body) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT DO UPDATE SET revision=excluded.revision, body=excluded.body`, group.kind, group.userID, id, revision, now[id]); err != nil {
			return 0, fmt.Errorf("set row: %w", err)
		}
	}

	if group.kind == db.LibraryAlbum && len(changed) > 0 {
		// an artist can have the cover of any of their albums
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO library_dirty
			SELECT ?, 0, artist_id FROM album_credits WHERE album_id IN (SELECT value FROM json_each(?))
			UNION
			SELECT ?, 0, artist_id FROM tracks JOIN track_credits ON track_credits.track_id=tracks.id
				WHERE tracks.album_id IN (SELECT value FROM json_each(?))`,
			db.LibraryArtist, jsonList(changed), db.LibraryArtist, jsonList(changed)); err != nil {
			return 0, fmt.Errorf("mark artists of albums: %w", err)
		}
	}
	return revision, nil
}

func (l *Library) table(kind db.LibraryKind) *table {
	return l.tables[slices.IndexFunc(l.tables, func(t *table) bool { return t.kind == kind })]
}

// rowKeys are rows of the same kind and user
type rowKeys struct {
	kind   db.LibraryKind
	userID int
	ids    []int
}

type rowKey struct {
	kind   db.LibraryKind
	userID int
	id     int
}

func queryRowKeys(ctx context.Context, q querier, query string, args ...any) ([]rowKey, error) {
	res, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer res.Close()
	var ret []rowKey
	for res.Next() {
		var key rowKey
		if err := res.Scan(&key.kind, &key.userID, &key.id); err != nil {
			return nil, err
		}
		ret = append(ret, key)
	}
	return ret, res.Err()
}

func groupRowKeys(keys []rowKey) []rowKeys {
	slices.SortFunc(keys, func(a, b rowKey) int {
		return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.userID, b.userID), cmp.Compare(a.id, b.id))
	})
	var ret []rowKeys
	for _, key := range keys {
		if n := len(ret); n == 0 || ret[n-1].kind != key.kind || ret[n-1].userID != key.userID {
			ret = append(ret, rowKeys{kind: key.kind, userID: key.userID})
		}
		last := &ret[len(ret)-1]
		last.ids = append(last.ids, key.id)
	}
	return ret
}

func queryBodies(ctx context.Context, q querier, group rowKeys) (map[int][]byte, error) {
	res, err := q.QueryContext(ctx, `SELECT id, body FROM library_rows
		WHERE kind=? AND user_id=? AND id IN (SELECT value FROM json_each(?))`, group.kind, group.userID, jsonList(group.ids))
	if err != nil {
		return nil, err
	}
	defer res.Close()
	ret := make(map[int][]byte, len(group.ids))
	for res.Next() {
		var id int
		var body []byte
		if err := res.Scan(&id, &body); err != nil {
			return nil, err
		}
		ret[id] = body
	}
	return ret, res.Err()
}

func jsonList(ids []int) string {
	list, _ := json.Marshal(ids)
	return string(list)
}

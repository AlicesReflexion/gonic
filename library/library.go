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
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/scrobble"
)

// syncChunk is how many rows Sync looks at in one transaction. others can't write meanwhile
const syncChunk = 500

const maxSyncPause = 200 * time.Millisecond

// MusicFolder is one of the directories with music. albums refer to it by its index
type MusicFolder struct {
	Name, Path string
}

type Library struct {
	db           *sql.DB
	musicFolders []MusicFolder
	tables       []*table
	generation   string
	scrobbles    *scrobble.Queue

	syncMu sync.Mutex

	buildMu sync.Mutex
	filesMu sync.Mutex
	files   map[int]file // by user

	kick      chan struct{} // makes Run sync soon
	changedMu sync.Mutex
	changed   chan struct{}
}

func New(ctx context.Context, dbc *db.DB, musicFolders []MusicFolder, scrobbles *scrobble.Queue) (*Library, error) {
	l := &Library{
		db:           dbc.DB.DB(),
		musicFolders: musicFolders,
		tables:       newTables(musicFolders),
		generation:   rand.Text(),
		scrobbles:    scrobbles,
		files:        map[int]file{},
		kick:         make(chan struct{}, 1),
		changed:      make(chan struct{}),
	}
	if err := l.start(ctx); err != nil {
		return nil, fmt.Errorf("start library: %w", err)
	}
	return l, nil
}

// start begins a new generation, and drops what no client can need anymore
func (l *Library) start(ctx context.Context) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// what is stored is of no use if it would look different now. no known generations means that
	// every client has to start over too
	format := l.format()
	res, err := tx.ExecContext(ctx, `UPDATE library_state SET format=? WHERE format<>?`, format, format)
	if err != nil {
		return fmt.Errorf("set format: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		for _, stmt := range []string{
			`INSERT OR IGNORE INTO library_dirty SELECT kind, user_id, id FROM library_rows WHERE body IS NOT NULL`,
			// there may be rows now that weren't before
			fmt.Sprintf(`INSERT OR IGNORE INTO library_dirty
				SELECT %d, 0, id FROM albums UNION ALL SELECT %d, 0, id FROM artists UNION ALL
				SELECT %d, 0, id FROM tracks UNION ALL SELECT %d, 0, id FROM genres UNION ALL
				SELECT %d, 0, id FROM song_links UNION ALL SELECT %d, 0, id FROM composers UNION
				SELECT %d, 0, id FROM works UNION
				SELECT %d, 0, track_id FROM song_works`,
				db.LibraryAlbum, db.LibraryArtist, db.LibrarySong, db.LibraryGenre, db.LibraryRelation,
				db.LibraryComposer, db.LibraryPiece, db.LibraryPerformance),
			`DELETE FROM library_rows`,
			`DELETE FROM library_generations`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("start over: %w", err)
			}
		}
	}

	// at least maxChanges rows are newer than what is deleted here, so parseToken turns away every
	// client that would miss it
	var oldest int64
	err = tx.QueryRowContext(ctx, `SELECT revision FROM library_rows ORDER BY revision DESC LIMIT 1 OFFSET ?`, maxChanges).Scan(&oldest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("get oldest revision: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM library_rows WHERE body IS NULL AND revision<=?`, oldest); err != nil {
		return fmt.Errorf("delete removed rows: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM library_generations
		WHERE number<(SELECT max(number) FROM library_generations WHERE revision<=?)`, oldest); err != nil {
		return fmt.Errorf("delete generations: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO library_generations (id, revision) SELECT ?, revision FROM library_state`, l.generation); err != nil {
		return fmt.Errorf("add generation: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM library_messages WHERE created<?`, time.Now().Add(-messageMaxAge).UnixMilli()); err != nil {
		return fmt.Errorf("delete old messages: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// format is different whenever rows could look different. increase the number if that is because of
// one of the convert funcs
func (l *Library) format() string {
	hash := sha256.New()
	fmt.Fprint(hash, 1, l.musicFolders)
	for _, t := range l.tables {
		fmt.Fprint(hash, t.query(0))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// Sync gives a revision to everything that changed since the last call
func (l *Library) Sync(ctx context.Context) error {
	l.syncMu.Lock()
	defer l.syncMu.Unlock()

	// don't write when there is nothing to do. that would count as a change to the database, and have
	// us called again
	var dirty bool
	if err := l.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM library_dirty)`).Scan(&dirty); err != nil {
		return fmt.Errorf("check for changes: %w", err)
	}

	// a chunk that isn't full had everything there was. what a scan adds in the meantime can wait for
	// the next call, going after it would slow it down
	for dirty {
		n, took, err := l.syncSome(ctx)
		if err != nil {
			return err
		}
		if n < syncChunk {
			break
		}
		// others that want to write don't queue up, they only try again now and then. so let them have
		// the database half of the time
		if !sleep(ctx, min(took, maxSyncPause), nil) {
			return ctx.Err()
		}
	}
	return nil
}

// syncSome syncs one chunk. it returns its size, and how long others couldn't write
func (l *Library) syncSome(ctx context.Context) (int, time.Duration, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// start with a write. a transaction that starts with a read fails if someone else writes before
	// it does, while this one waits for its turn
	if _, err := tx.ExecContext(ctx, `UPDATE library_state SET revision=revision`); err != nil {
		return 0, 0, fmt.Errorf("lock: %w", err)
	}
	start := time.Now()
	var before int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM library_state`).Scan(&before); err != nil {
		return 0, 0, fmt.Errorf("get revision: %w", err)
	}
	revision := before

	// from the end, as what belongs to users is there. that way a new star doesn't wait for a big scan
	dirty, err := queryRowKeys(ctx, tx, `SELECT kind, user_id, id FROM library_dirty
		ORDER BY kind DESC, user_id DESC, id DESC LIMIT ?`, syncChunk)
	if err != nil {
		return 0, 0, fmt.Errorf("get dirty rows: %w", err)
	}
	if len(dirty) == 0 {
		return 0, 0, nil // the last chunk was full, but had everything. don't commit, see Sync
	}
	for _, group := range groupRowKeys(dirty) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM library_dirty
			WHERE kind=? AND user_id=? AND id IN (SELECT value FROM json_each(?))`, group.kind, group.userID, jsonList(group.ids)); err != nil {
			return 0, 0, fmt.Errorf("delete dirty rows: %w", err)
		}
		if revision, err = l.syncGroup(ctx, tx, group, revision); err != nil {
			return 0, 0, err
		}
	}

	if _, err := tx.ExecContext(ctx, `UPDATE library_state SET revision=?`, revision); err != nil {
		return 0, 0, fmt.Errorf("set revision: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit: %w", err)
	}
	if revision > before {
		l.setChanged()
	}
	return len(dirty), time.Since(start), nil
}

// syncGroup returns the last revision it gave out
func (l *Library) syncGroup(ctx context.Context, tx *sql.Tx, group rowKeys, revision int64) (int64, error) {
	before, err := queryBodies(ctx, tx, group)
	if err != nil {
		return 0, fmt.Errorf("get rows: %w", err)
	}
	now, err := l.tables[l.tableIndex(group.kind)].load(ctx, tx, group.userID, group.ids)
	if err != nil {
		return 0, err
	}

	set, err := tx.PrepareContext(ctx, `INSERT INTO library_rows (kind, user_id, id, revision, body) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT DO UPDATE SET revision=excluded.revision, body=excluded.body`)
	if err != nil {
		return 0, fmt.Errorf("prepare: %w", err)
	}
	defer set.Close()
	for _, id := range group.ids {
		// rows that don't exist have no body
		if bytes.Equal(before[id], now[id]) {
			continue
		}
		revision++
		if _, err := set.ExecContext(ctx, group.kind, group.userID, id, revision, now[id]); err != nil {
			return 0, fmt.Errorf("set row: %w", err)
		}
	}

	return revision, nil
}

func (l *Library) tableIndex(kind db.LibraryKind) int {
	return slices.IndexFunc(l.tables, func(t *table) bool { return t.kind == kind })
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

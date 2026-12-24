package library

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"go.senan.xyz/gonic/db"
)

// Version is the version of what clients get
const Version = 1

const (
	// pageRows is how many rows there are in one Changes
	pageRows = 1000
	// maxChanges is how many rows can have changed until loading the file again is the better way to
	// catch up
	maxChanges = 10_000
	// maxFileAge is how many revisions a file can be behind before it is built again
	maxFileAge = 1000
)

// ErrReset means that there are no changes for a revision, and the client has to load the file again
var ErrReset = errors.New("unknown or too old revision")

// readOnly is for transactions that would keep others from writing otherwise
//
//nolint:gochecknoglobals
var readOnly = &sql.TxOptions{ReadOnly: true}

// File returns everything in the library and what belongs to the user, as gzipped JSON. it can be
// somewhat out of date, the changes since its revision make up for that
func (l *Library) File(ctx context.Context, userID int) ([]byte, error) {
	if f, err := l.lastFile(ctx, userID); f.data != nil || err != nil {
		return f.data, err
	}

	// one at a time, they need some memory. and maybe someone else just built this one
	l.buildMu.Lock()
	defer l.buildMu.Unlock()
	if f, err := l.lastFile(ctx, userID); f.data != nil || err != nil {
		return f.data, err
	}
	// mostly for a new database, which would give an empty file
	if err := l.Sync(ctx); err != nil {
		return nil, fmt.Errorf("sync: %w", err)
	}
	f, err := l.buildFile(ctx, userID)
	if err != nil {
		return nil, err
	}
	l.filesMu.Lock()
	defer l.filesMu.Unlock()
	l.files[userID] = f
	return f.data, nil
}

// lastFile returns the last file that was built for the user, or an empty one if it is too old
func (l *Library) lastFile(ctx context.Context, userID int) (file, error) {
	l.filesMu.Lock()
	f := l.files[userID]
	l.filesMu.Unlock()
	if f.data == nil {
		return file{}, nil
	}

	var revision int64
	if err := l.db.QueryRowContext(ctx, `SELECT revision FROM library_state`).Scan(&revision); err != nil {
		return file{}, fmt.Errorf("get revision: %w", err)
	}
	if revision-f.revision > maxFileAge {
		return file{}, nil
	}
	return f, nil
}

type file struct {
	revision int64
	data     []byte
}

func (l *Library) buildFile(ctx context.Context, userID int) (file, error) {
	tx, err := l.db.BeginTx(ctx, readOnly)
	if err != nil {
		return file{}, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM library_state`).Scan(&revision); err != nil {
		return file{}, fmt.Errorf("get revision: %w", err)
	}

	var tables []*rows
	for _, t := range l.tables {
		rows, err := l.storedRows(ctx, tx, t, userID)
		if err != nil {
			return file{}, fmt.Errorf("get %s: %w", t.name, err)
		}
		tables = append(tables, rows)
	}
	_ = tx.Rollback() // compressing takes a while, and doesn't need it

	var folders []string
	for _, f := range l.musicFolders {
		folders = append(folders, f.Name)
	}
	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	fmt.Fprintf(gz, `{"version":%d,"revision":%q,"musicFolders":%s,"tables":{`, Version, l.token(userID, revision), appendList(nil, folders))
	for i, rows := range tables {
		if i > 0 {
			_, _ = gz.Write([]byte{','})
		}
		rows.writeTo(gz)
	}
	_, _ = gz.Write([]byte("}}"))
	if err := gz.Close(); err != nil {
		return file{}, fmt.Errorf("compress: %w", err)
	}
	return file{revision: revision, data: bytes.Clone(data.Bytes())}, nil // the buffer is larger
}

// storedRows returns all rows of a table
func (l *Library) storedRows(ctx context.Context, q querier, t *table, userID int) (*rows, error) {
	if !t.ofUser {
		userID = 0
	}
	res, err := q.QueryContext(ctx, `SELECT body FROM library_rows
		WHERE kind=? AND user_id=? AND body IS NOT NULL ORDER BY id`, t.kind, userID)
	if err != nil {
		return nil, err
	}
	defer res.Close()
	ret := newRows(t)
	for res.Next() {
		var body sql.RawBytes
		if err := res.Scan(&body); err != nil {
			return nil, err
		}
		ret.add(body)
	}
	return ret, res.Err()
}

// Changes is what changed after a revision
type Changes struct {
	Revision string // what a client has once it has these
	More     bool   // there can be more after Revision
	Empty    bool
	Data     []byte // JSON
}

// Changes returns the first changes after a revision. the error is ErrReset if they aren't known
func (l *Library) Changes(ctx context.Context, userID int, since string) (*Changes, error) {
	tx, err := l.db.BeginTx(ctx, readOnly)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM library_state`).Scan(&revision); err != nil {
		return nil, fmt.Errorf("get revision: %w", err)
	}
	from, err := parseToken(ctx, tx, since, userID, revision)
	if err != nil {
		return nil, err
	}

	// the + is there to have it use the index on revision
	res, err := tx.QueryContext(ctx, `SELECT kind, id, revision, body FROM library_rows
		WHERE revision>? AND +user_id IN (0, ?) ORDER BY revision LIMIT ?`, from, userID, pageRows)
	if err != nil {
		return nil, fmt.Errorf("query changes: %w", err)
	}
	defer res.Close()

	changed := make([]*rows, len(l.tables))
	removed := make([][]string, len(l.tables))
	var count int
	var last int64
	for ; res.Next(); count++ {
		var kind db.LibraryKind
		var id int
		var body sql.RawBytes
		if err := res.Scan(&kind, &id, &last, &body); err != nil {
			return nil, fmt.Errorf("scan changes: %w", err)
		}
		i := l.tableIndex(kind)
		if body == nil {
			removed[i] = append(removed[i], l.tables[i].id(id))
			continue
		}
		if changed[i] == nil {
			changed[i] = newRows(l.tables[i])
		}
		changed[i].add(body)
	}
	if err := res.Err(); err != nil {
		return nil, fmt.Errorf("get changes: %w", err)
	}
	ret := &Changes{Revision: l.token(userID, revision), More: count == pageRows, Empty: count == 0}
	if ret.More {
		// a row that changed again since last isn't in this page. so this is only good for a database
		// that has that change, and not for a backup from before
		ret.Revision = fmt.Sprintf("%s.%d", l.token(userID, last), revision)
	}
	var data bytes.Buffer
	fmt.Fprintf(&data, `{"type":"changes","revision":%q,"more":%t,"tables":{`, ret.Revision, ret.More)
	sep := ""
	for _, rows := range changed {
		if rows != nil {
			data.WriteString(sep)
			rows.writeTo(&data)
			sep = ","
		}
	}
	data.WriteString(`},"removed":{`)
	sep = ""
	for i, ids := range removed {
		if ids != nil {
			fmt.Fprintf(&data, `%s%q:%s`, sep, l.tables[i].name, appendList(nil, ids))
			sep = ","
		}
	}
	data.WriteString("}}")
	ret.Data = data.Bytes()
	return ret, nil
}

// token is a revision as clients know it. it has the run of the server that gave it out, which tells
// if the database was replaced by another one or an older copy since then. the numbers alone would
// mean something else there. the user is for clients that only know them by name, which can change
func (l *Library) token(userID int, revision int64) string {
	return fmt.Sprintf("%s.%d.%d", l.generation, userID, revision)
}

func parseToken(ctx context.Context, tx *sql.Tx, token string, userID int, current int64) (int64, error) {
	generation, rest, _ := strings.Cut(token, ".")
	var numbers []int64
	for s := range strings.SplitSeq(rest, ".") {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 0 {
			return 0, ErrReset
		}
		numbers = append(numbers, n)
	}
	if len(numbers) == 2 {
		numbers = append(numbers, numbers[1])
	}
	if len(numbers) != 3 || numbers[0] != int64(userID) {
		return 0, ErrReset
	}
	revision, seen := numbers[1], numbers[2] // the last one is from Changes

	// a generation ends where the next one starts
	var end int64
	err := tx.QueryRowContext(ctx, `SELECT coalesce((
			SELECT revision FROM library_generations next WHERE next.number>g.number ORDER BY next.number LIMIT 1
		), ?) FROM library_generations g WHERE id=?`, current, generation).Scan(&end)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrReset
	}
	if err != nil {
		return 0, fmt.Errorf("get generation: %w", err)
	}
	if revision > seen || seen > end {
		return 0, ErrReset
	}
	if current-revision < maxChanges {
		return revision, nil // every row has a revision of its own
	}

	// where this returns ErrReset, start can have deleted some of the removed rows. but at least
	// maxChanges newer rows are always left, and their number never goes down
	var newer int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM library_rows WHERE revision>? LIMIT ?)`,
		revision, maxChanges).Scan(&newer); err != nil {
		return 0, fmt.Errorf("count changes: %w", err)
	}
	if newer >= maxChanges {
		return 0, ErrReset
	}
	return revision, nil
}

// rows collects rows as a JSON array for each column, which is smaller than an array of rows, and
// quicker to parse
type rows struct {
	table   *table
	columns [][]byte // without the brackets
}

func newRows(t *table) *rows {
	return &rows{table: t, columns: make([][]byte, 1+len(t.columns))}
}

func (r *rows) add(body []byte) {
	for i := range r.columns {
		var cell []byte
		cell, body, _ = bytes.Cut(body, []byte{bodySep})
		if len(r.columns[i]) > 0 {
			r.columns[i] = append(r.columns[i], ',')
		}
		r.columns[i] = append(r.columns[i], cell...)
	}
}

// writeTo leaves errors to w, which is a buffer or has the last word when it is closed
func (r *rows) writeTo(w io.Writer) {
	fmt.Fprintf(w, `%q:{"id":[`, r.table.name)
	_, _ = w.Write(r.columns[0])
	for i, c := range r.table.columns {
		fmt.Fprintf(w, `],%q:[`, c.name)
		_, _ = w.Write(r.columns[i+1])
	}
	_, _ = w.Write([]byte("]}"))
}

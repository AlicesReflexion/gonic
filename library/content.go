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

// File returns everything in the library and what belongs to the user, as gzipped JSON. it can be
// somewhat out of date, the changes since its revision make up for that
func (l *Library) File(ctx context.Context, userID int) ([]byte, error) {
	if err := l.Sync(ctx); err != nil {
		return nil, fmt.Errorf("sync: %w", err)
	}

	l.filesMu.Lock()
	defer l.filesMu.Unlock()

	var revision int64
	if err := l.db.QueryRowContext(ctx, `SELECT revision FROM library_state`).Scan(&revision); err != nil {
		return nil, fmt.Errorf("get revision: %w", err)
	}
	if f, ok := l.files[userID]; ok && revision-f.revision <= maxFileAge {
		return f.data, nil
	}
	f, err := l.buildFile(ctx, userID)
	if err != nil {
		return nil, err
	}
	l.files[userID] = f
	return f.data, nil
}

type file struct {
	revision int64
	data     []byte
}

func (l *Library) buildFile(ctx context.Context, userID int) (file, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return file{}, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM library_state`).Scan(&revision); err != nil {
		return file{}, fmt.Errorf("get revision: %w", err)
	}

	var folders []string
	for _, f := range l.musicFolders {
		folders = append(folders, f.Name)
	}

	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	fmt.Fprintf(gz, `{"version":%d,"revision":%q,"musicFolders":%s,"tables":{`, Version, l.token(revision), appendList(nil, folders))
	for i, t := range l.tables {
		rows, err := l.storedRows(ctx, tx, t, userID)
		if err != nil {
			return file{}, fmt.Errorf("get %s: %w", t.name, err)
		}
		if i > 0 {
			_, _ = gz.Write([]byte{','})
		}
		rows.writeTo(gz)
	}
	_, _ = gz.Write([]byte("}}"))
	if err := gz.Close(); err != nil {
		return file{}, fmt.Errorf("compress: %w", err)
	}
	return file{revision: revision, data: data.Bytes()}, nil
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
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM library_state`).Scan(&revision); err != nil {
		return nil, fmt.Errorf("get revision: %w", err)
	}
	from, err := parseToken(ctx, tx, since, revision)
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
	more := count == pageRows
	if more {
		revision = last
	}

	ret := &Changes{Revision: l.token(revision), More: more, Empty: count == 0}
	var data bytes.Buffer
	fmt.Fprintf(&data, `{"type":"changes","revision":%q,"more":%t,"tables":{`, ret.Revision, more)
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
// mean something else there
func (l *Library) token(revision int64) string {
	return l.generation + "." + strconv.FormatInt(revision, 10)
}

func parseToken(ctx context.Context, tx *sql.Tx, token string, current int64) (int64, error) {
	generation, number, _ := strings.Cut(token, ".")
	revision, err := strconv.ParseInt(number, 10, 64)
	if err != nil {
		return 0, ErrReset
	}

	// a generation ends where the next one starts
	var end int64
	err = tx.QueryRowContext(ctx, `SELECT coalesce((
			SELECT revision FROM library_generations next WHERE next.number>g.number ORDER BY next.number LIMIT 1
		), ?) FROM library_generations g WHERE id=?`, current, generation).Scan(&end)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrReset
	}
	if err != nil {
		return 0, fmt.Errorf("get generation: %w", err)
	}
	if revision > end {
		return 0, ErrReset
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

func (r *rows) writeTo(w io.Writer) {
	fmt.Fprintf(w, `%q:{"id":[%s]`, r.table.name, r.columns[0])
	for i, c := range r.table.columns {
		fmt.Fprintf(w, `,%q:[%s]`, c.name, r.columns[i+1])
	}
	_, _ = w.Write([]byte{'}'})
}

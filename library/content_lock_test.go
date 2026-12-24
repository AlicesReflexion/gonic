//go:build !nowasm

package library

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/deps"
)

// reading must not wait for a scan, and the other way around. the cgo driver has no read-only
// transactions, so there it does
func TestReadWhileWriting(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "gonic.db")
	newFixture(t).exec(`VACUUM INTO ?`, path) // databases in memory have only one connection
	dbc, err := db.New(path, deps.DBDriverOptions(), false)
	require.NoError(t, err)
	defer dbc.Close()
	l, err := New(t.Context(), dbc, nil, nil)
	require.NoError(t, err)
	_, err = l.File(t.Context(), 1)
	require.NoError(t, err)
	_, err = l.db.Exec(`INSERT INTO library_dirty VALUES (?, 0, 1)`, db.LibrarySong)
	require.NoError(t, err)

	tx, err := l.db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck
	_, err = tx.Exec(`UPDATE library_state SET revision=revision`)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = l.File(ctx, 1)
	require.NoError(t, err)
	_, err = l.buildFile(ctx, 1)
	require.NoError(t, err)
	_, err = l.Changes(ctx, 1, l.token(1, 0))
	require.NoError(t, err)
}

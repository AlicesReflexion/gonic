package library

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// writes that don't change the library, like those of Run itself, don't hold up the next change
func TestRunPausesOnlyAfterChanges(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	notify, done := make(chan struct{}), make(chan error)
	go func() { done <- f.Run(ctx, notify, func() bool { return false }) }()

	wake := func() time.Duration {
		start := time.Now()
		notify <- struct{}{} // taken when it is waiting
		return time.Since(start)
	}
	wake()
	for range 5 {
		require.Less(t, wake(), syncInterval/2)
	}

	// one pause for the change, which the last sync may have seen already
	start := time.Now()
	f.exec(`UPDATE tracks SET tag_title='changed'`)
	wake()
	wake()
	require.Greater(t, time.Since(start), syncInterval/2)

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

package library

import (
	"context"
	"log"
	"time"
)

const (
	syncInterval     = 500 * time.Millisecond
	syncIntervalScan = 5 * time.Second // clients don't need every album of a scan at once
	syncRetry        = 10 * time.Second
)

// Run syncs whenever something writes to the database, which notify tells, until ctx is done
func (l *Library) Run(ctx context.Context, notify <-chan struct{}, isScanning func() bool) error {
	for {
		changed := l.Changed()
		var retry <-chan time.Time
		if err := l.Sync(ctx); err != nil && ctx.Err() == nil {
			log.Printf("error syncing library: %v", err)
			retry = time.After(syncRetry)
		}
		// it wakes up for its own changes too, and then there is no need to pause
		select {
		case <-changed:
			sleep(ctx, syncInterval, nil)
		default:
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-l.kick:
		case <-retry:
		case <-notify:
			if isScanning() {
				sleep(ctx, syncIntervalScan, l.kick)
			}
		}
	}
}

// sleep is cut short by wake. it returns whether ctx is still good
func sleep(ctx context.Context, d time.Duration, wake <-chan struct{}) bool {
	select {
	case <-ctx.Done():
	case <-wake:
	case <-time.After(d):
	}
	return ctx.Err() == nil
}

// Changed returns a channel that is closed at the next change. to not miss one, call it before
// Changes
func (l *Library) Changed() <-chan struct{} {
	l.changedMu.Lock()
	defer l.changedMu.Unlock()
	return l.changed
}

func (l *Library) setChanged() {
	l.changedMu.Lock()
	defer l.changedMu.Unlock()
	close(l.changed)
	l.changed = make(chan struct{})
}

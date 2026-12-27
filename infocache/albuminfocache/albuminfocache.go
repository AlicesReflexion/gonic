//nolint:revive
package albuminfocache

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jinzhu/gorm"
	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/lastfm"
	"go.senan.xyz/gonic/musicbrainz"
	"golang.org/x/sync/singleflight"
)

const (
	keepFor                    = 30 * time.Hour * 24
	asyncQueueSize             = 128
	asyncLookupTimeout         = 30 * time.Second
	asyncFailureBackoff        = 5 * time.Minute
	maxBackoffEntries          = 1024
	settingHasUnconfiguredRows = db.SettingKey("album_info_unconfigured_cached")
)

type AlbumInfoCache struct {
	db           *db.DB
	lastfmClient *lastfm.Client
	mbClient     *musicbrainz.Client

	now                  func() time.Time
	onSingleflightJoined func()

	sf singleflight.Group
	wg sync.WaitGroup

	mu             sync.Mutex
	active         bool
	running        bool
	stopped        bool
	lastConfigured bool
	runCtx         context.Context
	queue          chan int
	queued         map[int]struct{}
	failedUntil    map[int]time.Time
}

var errLookupInBackoff = errors.New("album info lookup in backoff")

func New(db *db.DB, lastfmClient *lastfm.Client, mbClient *musicbrainz.Client) *AlbumInfoCache {
	return &AlbumInfoCache{
		db:           db,
		lastfmClient: lastfmClient,
		mbClient:     mbClient,
		now:          time.Now,
		queue:        make(chan int, asyncQueueSize),
		queued:       make(map[int]struct{}),
		failedUntil:  make(map[int]time.Time),
	}
}

// Run processes asynchronous album info refresh requests until ctx is cancelled.
// Any in-flight lookup is cancelled and awaited before Run returns.
func (a *AlbumInfoCache) Run(ctx context.Context) error {
	a.mu.Lock()
	if a.active {
		a.mu.Unlock()
		return fmt.Errorf("album info cache worker already running")
	}
	a.active = true
	a.running = true
	a.stopped = false
	a.runCtx = ctx
	a.mu.Unlock()

	defer func() {
		a.mu.Lock()
		a.running = false
		a.stopped = true
		a.runCtx = nil
		for {
			select {
			case id := <-a.queue:
				delete(a.queued, id)
			default:
				goto drained
			}
		}
	drained:
		a.mu.Unlock()
		a.wg.Wait()
		a.mu.Lock()
		a.active = false
		a.mu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case albumID := <-a.queue:
			a.refreshOne(ctx, albumID)
		}
	}
}

func (a *AlbumInfoCache) syncConfigState() {
	if a.lastfmClient == nil {
		return
	}
	configured := a.lastfmClient.IsConfigured()
	a.mu.Lock()
	transitioned := configured && !a.lastConfigured
	if transitioned {
		clear(a.failedUntil)
	}
	a.lastConfigured = configured
	a.mu.Unlock()

	if transitioned {
		hasUnconfigured, err := a.db.GetSetting(settingHasUnconfiguredRows)
		if err != nil {
			log.Printf("error checking unconfigured album info flag: %v", err)
			a.mu.Lock()
			a.lastConfigured = false
			a.mu.Unlock()
			return
		}
		if hasUnconfigured == "1" {
			// Expire rows cached while Last.fm was unconfigured so they lazily enrich on view.
			// This may also lazily re-check prior "album not found" (code 6) rows once.
			if err := a.db.Transaction(func(tx *db.DB) error {
				if err := tx.Model(&db.AlbumInfo{}).
					Where("last_fm_url = '' AND last_fm_notes = '' AND last_fm_genres = ''").
					UpdateColumn("updated_at", time.Time{}).Error; err != nil {
					return fmt.Errorf("expire unenriched album info rows: %w", err)
				}
				if err := tx.SetSetting(settingHasUnconfiguredRows, ""); err != nil {
					return fmt.Errorf("clear unconfigured album info flag: %w", err)
				}
				return nil
			}); err != nil {
				log.Printf("error expiring unenriched album info rows: %v", err)
				a.mu.Lock()
				a.lastConfigured = false
				a.mu.Unlock()
			}
		}
	}
}

func (a *AlbumInfoCache) inFailureBackoff(albumID int) bool {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	until, ok := a.failedUntil[albumID]
	if !ok {
		return false
	}
	if now.Before(until) {
		return true
	}
	delete(a.failedUntil, albumID)
	return false
}

func (a *AlbumInfoCache) recordFailure(albumID int) {
	now := a.now()
	a.mu.Lock()
	a.recordFailureLocked(albumID, now)
	a.mu.Unlock()
}

func (a *AlbumInfoCache) clearFailure(albumID int) {
	a.mu.Lock()
	delete(a.failedUntil, albumID)
	a.mu.Unlock()
}

// GetCachedAndRefresh returns any cached AlbumInfo immediately without blocking
// on upstream requests. When the entry is missing or expired, it schedules an
// asynchronous refresh on the background worker (when Run is active).
// On a cold miss with no cached row, it returns (nil, nil).
func (a *AlbumInfoCache) GetCachedAndRefresh(ctx context.Context, albumID int) (*db.AlbumInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.syncConfigState()

	var albumInfo db.AlbumInfo
	if err := a.db.Find(&albumInfo, "id=?", albumID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("find album info in db: %w", err)
	}

	if albumInfo.ID == 0 {
		a.enqueueRefresh(albumID)
		return nil, nil
	}
	if a.now().Sub(albumInfo.UpdatedAt) > keepFor {
		a.enqueueRefresh(albumID)
	}

	return &albumInfo, nil
}

func (a *AlbumInfoCache) enqueueRefresh(albumID int) bool {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.stopped {
		return false
	}
	if _, ok := a.queued[albumID]; ok {
		return false
	}
	if until, ok := a.failedUntil[albumID]; ok {
		if now.Before(until) {
			return false
		}
		delete(a.failedUntil, albumID)
	}

	select {
	case a.queue <- albumID:
		a.queued[albumID] = struct{}{}
		return true
	default:
		return false
	}
}

func (a *AlbumInfoCache) recordFailureLocked(albumID int, now time.Time) {
	if len(a.failedUntil) >= maxBackoffEntries {
		for id, until := range a.failedUntil {
			if !now.Before(until) {
				delete(a.failedUntil, id)
			}
		}
		if len(a.failedUntil) >= maxBackoffEntries {
			var oldestID int
			var oldestUntil time.Time
			first := true
			for id, until := range a.failedUntil {
				if first || until.Before(oldestUntil) {
					oldestID = id
					oldestUntil = until
					first = false
				}
			}
			if !first {
				delete(a.failedUntil, oldestID)
			}
		}
	}
	a.failedUntil[albumID] = now.Add(asyncFailureBackoff)
}

func (a *AlbumInfoCache) refreshOne(ctx context.Context, albumID int) {
	const (
		refreshSkipped = iota
		refreshSucceeded
		refreshFailed
	)
	outcome := refreshSkipped
	defer func() {
		a.mu.Lock()
		delete(a.queued, albumID)
		switch outcome {
		case refreshFailed:
			if ctx.Err() == nil {
				a.recordFailureLocked(albumID, a.now())
			}
		case refreshSucceeded:
			delete(a.failedUntil, albumID)
		}
		a.mu.Unlock()
	}()

	if ctx.Err() != nil {
		return
	}
	if a.inFailureBackoff(albumID) {
		return
	}

	var album db.Album
	if err := a.db.Find(&album, "id=?", albumID).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			log.Printf("error finding album %d for async info refresh: %v", albumID, err)
		}
		outcome = refreshFailed
		return
	}
	if album.TagAlbumArtist == "" || album.TagTitle == "" {
		outcome = refreshFailed
		return
	}

	var albumInfo db.AlbumInfo
	if err := a.db.Find(&albumInfo, "id=?", albumID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		log.Printf("error finding album info %d for async refresh: %v", albumID, err)
		outcome = refreshFailed
		return
	}
	if albumInfo.ID != 0 && a.now().Sub(albumInfo.UpdatedAt) <= keepFor {
		return
	}

	if _, err := a.lookupShared(ctx, &album); err != nil {
		if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
			log.Printf("error refreshing album info for %q: %v", album.TagTitle, err)
			outcome = refreshFailed
		}
		return
	}
	outcome = refreshSucceeded
}

func (a *AlbumInfoCache) lookupShared(ctx context.Context, album *db.Album) (*db.AlbumInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	a.mu.Lock()
	useWorkerCtx := a.running
	a.mu.Unlock()

	key := strconv.Itoa(album.ID)
	ch := a.sf.DoChan(key, func() (any, error) {
		var current db.AlbumInfo
		if err := a.db.Find(&current, "id=?", album.ID).Error; err == nil &&
			current.ID != 0 && a.now().Sub(current.UpdatedAt) <= keepFor {
			return &current, nil
		}

		if !useWorkerCtx {
			return a.Lookup(ctx, album)
		}
		a.mu.Lock()
		if !a.running {
			a.mu.Unlock()
			return nil, context.Canceled
		}
		baseCtx := a.runCtx
		a.wg.Add(1)
		a.mu.Unlock()
		defer a.wg.Done()

		lookupCtx, cancel := context.WithTimeout(baseCtx, asyncLookupTimeout)
		defer cancel()
		return a.Lookup(lookupCtx, album)
	})
	if a.onSingleflightJoined != nil {
		a.onSingleflightJoined()
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		info := res.Val.(*db.AlbumInfo)
		cp := *info
		return &cp, nil
	}
}

func (a *AlbumInfoCache) GetOrLookup(ctx context.Context, albumID int) (*db.AlbumInfo, error) {
	a.syncConfigState()

	var album db.Album
	if err := a.db.Find(&album, "id=?", albumID).Error; err != nil {
		return nil, fmt.Errorf("find album in db: %w", err)
	}
	if album.TagAlbumArtist == "" || album.TagTitle == "" {
		return nil, fmt.Errorf("no metadata to look up")
	}

	var albumInfo db.AlbumInfo
	if err := a.db.Find(&albumInfo, "id=?", albumID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("find album info in db: %w", err)
	}

	if albumInfo.ID == 0 || a.now().Sub(albumInfo.UpdatedAt) > keepFor {
		if a.inFailureBackoff(albumID) {
			if albumInfo.ID != 0 {
				return &albumInfo, nil
			}
			return nil, errLookupInBackoff
		}
		refreshed, err := a.lookupShared(ctx, &album)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
				a.recordFailure(albumID)
			}
			if ctx.Err() == nil {
				var latest db.AlbumInfo
				if dbErr := a.db.Find(&latest, "id=?", albumID).Error; dbErr == nil && latest.ID != 0 {
					return &latest, nil
				}
				if albumInfo.ID != 0 {
					return &albumInfo, nil
				}
			}
			return nil, err
		}
		a.clearFailure(albumID)
		return refreshed, nil
	}

	return &albumInfo, nil
}

func (a *AlbumInfoCache) Get(ctx context.Context, albumID int) (*db.AlbumInfo, error) {
	var albumInfo db.AlbumInfo
	if err := a.db.Find(&albumInfo, "id=?", albumID).Error; err != nil {
		return nil, fmt.Errorf("find album info in db: %w", err)
	}
	return &albumInfo, nil
}

// shouldPreserveStaleOnLastFMError reports whether a Last.fm failure should keep
// UpdatedAt stale (triggering short backoff rather than a 30-day negative cache):
// true for transport/HTTP errors, transient API codes (8/11/16/29), and auth/key
// errors (10/26); false for permanent errors ("Album not found" code 6) and
// unconfigured credentials (which cache MB-only rows for 30d until credentials
// are added and syncConfigState expires them).
func shouldPreserveStaleOnLastFMError(err error) bool {
	if err == nil || errors.Is(err, lastfm.ErrNotConfigured) {
		return false
	}
	var apiErr *lastfm.APIError
	if errors.As(err, &apiErr) {
		return apiErr.IsTransient() || apiErr.IsAuthError()
	}
	return true
}

func (a *AlbumInfoCache) Lookup(ctx context.Context, album *db.Album) (*db.AlbumInfo, error) {
	var albumInfo db.AlbumInfo
	if err := a.db.Find(&albumInfo, "id=?", album.ID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("find album info: %w", err)
	}
	prevUpdatedAt := albumInfo.UpdatedAt
	albumInfo.ID = album.ID

	// lastfm is best-effort. without an api key these calls fail, but we can still resolve
	// musicbrainz facts from the album's tag-scanned mbid. only overwrite fields when we
	// actually have new data, so a transient failure can't blank the cached row
	var info lastfm.Album
	var lastfmErr error
	if a.lastfmClient != nil {
		info, lastfmErr = a.lastfmClient.AlbumGetInfoContext(ctx, album.TagAlbumArtist, album.TagTitle)
		if lastfmErr != nil && !errors.Is(lastfmErr, lastfm.ErrNotConfigured) {
			log.Printf("error getting lastfm album info for %q: %v", album.TagTitle, lastfmErr)
			// non-fatal
		}
	}

	if a.lastfmClient != nil && lastfmErr == nil {
		var names []string
		for _, tag := range info.Tags.Tag {
			if name := strings.TrimSpace(strings.ReplaceAll(tag.Name, ";", " ")); name != "" {
				names = append(names, name)
			}
		}
		albumInfo.SetLastFMGenres(names)
	}
	if info.URL != "" {
		albumInfo.LastFMURL = info.URL
	}

	mbid := cmp.Or(album.TagBrainzID, info.MBID, albumInfo.MusicBrainzID)
	albumInfo.MusicBrainzID = mbid

	release := musicBrainzRelease(ctx, a.mbClient, mbid)
	if release != nil {
		// Only the release group's disambiguation describes the album itself
		// ("Blue Album"). The release's describes the tagged edition
		// ("24bit/96kHz", "explicit", "deluxe edition"), which isn't album notes.
		albumInfo.MusicBrainzDisambiguation = ""
		if release.ReleaseGroup != nil {
			albumInfo.MusicBrainzDisambiguation = strings.TrimSpace(release.ReleaseGroup.Disambiguation)
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// If credentials were added while an unconfigured lookup was already in flight,
	// do not persist a fresh 30-day MB-only row after syncConfigState may have expired them.
	unconfiguredTurnedConfigured := a.lastfmClient != nil && errors.Is(lastfmErr, lastfm.ErrNotConfigured) && a.lastfmClient.IsConfigured()
	if a.lastfmClient != nil && (shouldPreserveStaleOnLastFMError(lastfmErr) || unconfiguredTurnedConfigured) {
		// Persist any newly resolved MusicBrainz facts without advancing UpdatedAt,
		// so transient/auth/raced Last.fm errors do not lock out enrichment for 30d.
		if release != nil {
			if err := a.db.Transaction(func(tx *db.DB) error {
				if err := saveInfo(tx, &albumInfo, info.Wiki.Content); err != nil {
					return fmt.Errorf("save musicbrainz info: %w", err)
				}
				if err := tx.Model(&albumInfo).UpdateColumn("updated_at", prevUpdatedAt).Error; err != nil {
					return fmt.Errorf("preserve stale updated_at: %w", err)
				}
				return nil
			}); err != nil {
				return nil, err
			}
		}
		return nil, fmt.Errorf("fetch album info: %w", lastfmErr)
	}

	if a.lastfmClient != nil && errors.Is(lastfmErr, lastfm.ErrNotConfigured) {
		if err := a.db.Transaction(func(tx *db.DB) error {
			if err := saveInfo(tx, &albumInfo, info.Wiki.Content); err != nil {
				return fmt.Errorf("save upstream info: %w", err)
			}
			if err := tx.SetSetting(settingHasUnconfiguredRows, "1"); err != nil {
				return fmt.Errorf("record unconfigured album info flag: %w", err)
			}
			return nil
		}); err != nil {
			return nil, err
		}
		return &albumInfo, nil
	}

	if err := a.db.Transaction(func(tx *db.DB) error {
		return saveInfo(tx, &albumInfo, info.Wiki.Content)
	}); err != nil {
		return nil, fmt.Errorf("save upstream info: %w", err)
	}

	return &albumInfo, nil
}

// saveInfo saves what a lookup found. the notes are taken from the db again, as an admin may
// have written some since the lookup started.
func saveInfo(tx *db.DB, albumInfo *db.AlbumInfo, lastFMNotes string) error {
	var current db.AlbumInfo
	if err := tx.Find(&current, "id=?", albumInfo.ID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("find current album info: %w", err)
	}
	albumInfo.Manual = current.Manual
	albumInfo.LastFMNotes = current.LastFMNotes
	if !current.Manual && lastFMNotes != "" {
		albumInfo.LastFMNotes = lastFMNotes
	}
	return tx.Save(albumInfo).Error
}

// SetManualNotes stores notes that lookups never replace. empty ones hand the album back to
// Last.fm, which is asked again the next time someone views the album.
func SetManualNotes(dbc *db.DB, albumID int, notes string) error {
	return dbc.Transaction(func(tx *db.DB) error {
		var info db.AlbumInfo
		if err := tx.Find(&info, "id=?", albumID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("find album info: %w", err)
		}
		switch {
		case notes == "" && !info.Manual:
			return nil
		case notes == "":
			return tx.Model(&info).UpdateColumns(map[string]any{
				"last_fm_notes": "", "manual": false, "updated_at": time.Unix(0, 0),
			}).Error
		case info.ID == 0:
			// expired from the start, so that the rest of the info still gets looked up
			return tx.Create(&db.AlbumInfo{
				ID: albumID, LastFMNotes: notes, Manual: true, UpdatedAt: time.Unix(0, 0),
			}).Error
		default:
			return tx.Model(&info).UpdateColumns(map[string]any{
				"last_fm_notes": notes, "manual": true,
			}).Error
		}
	})
}

func Notes(info *db.AlbumInfo) string {
	if info.Manual {
		return info.LastFMNotes
	}

	lastFMNotes := lastfm.CleanText(info.LastFMNotes)

	var mbInfo string
	if d := info.MusicBrainzDisambiguation; d != "" {
		mbInfo = upperFirst(d) + "."
	}

	switch {
	case lastFMNotes != "" && mbInfo != "":
		return lastFMNotes + "\n\n" + mbInfo
	case mbInfo != "":
		return mbInfo
	default:
		return lastFMNotes
	}
}

func musicBrainzRelease(ctx context.Context, mbClient *musicbrainz.Client, mbid string) *musicbrainz.Release {
	if mbClient == nil || mbid == "" {
		return nil
	}

	release, err := mbClient.GetRelease(ctx, mbid, "release-groups")
	if err != nil {
		log.Printf("error fetching musicbrainz release %s: %v", mbid, err)
		return nil
	}
	return release
}

func upperFirst(s string) string {
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

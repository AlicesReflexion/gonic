//nolint:revive
package artistinfocache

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
	keepFor             = 30 * time.Hour * 24
	asyncQueueSize      = 128
	asyncLookupTimeout  = 2 * time.Minute // musicbrainz related artists are walked at its rate limit
	asyncFailureBackoff = 5 * time.Minute
	maxBackoffEntries   = 1024
)

type ArtistInfoCache struct {
	db           *db.DB
	lastfmClient *lastfm.Client
	mbClient     *musicbrainz.Client

	now func() time.Time
	sf  singleflight.Group

	mu          sync.Mutex
	running     bool
	stopped     bool
	queue       chan int
	queued      map[int]struct{}
	failedUntil map[int]time.Time
}

func New(db *db.DB, lastfmClient *lastfm.Client, mbClient *musicbrainz.Client) *ArtistInfoCache {
	return &ArtistInfoCache{
		db:           db,
		lastfmClient: lastfmClient,
		mbClient:     mbClient,
		now:          time.Now,
		queue:        make(chan int, asyncQueueSize),
		queued:       make(map[int]struct{}),
		failedUntil:  make(map[int]time.Time),
	}
}

// Run processes refreshes scheduled by GetCachedAndRefresh until ctx is cancelled.
func (a *ArtistInfoCache) Run(ctx context.Context) error {
	a.mu.Lock()
	if a.running {
		a.mu.Unlock()
		return fmt.Errorf("artist info cache worker already running")
	}
	a.running = true
	a.stopped = false
	a.mu.Unlock()

	defer func() {
		a.mu.Lock()
		a.running = false
		a.stopped = true
		for len(a.queue) > 0 {
			delete(a.queued, <-a.queue)
		}
		a.mu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case artistID := <-a.queue:
			a.refreshOne(ctx, artistID)
		}
	}
}

// GetCachedAndRefresh returns the cached ArtistInfo without waiting on any upstream request.
// when the entry is missing or expired it schedules a refresh on the Run worker. on a cold
// miss it returns (nil, nil).
func (a *ArtistInfoCache) GetCachedAndRefresh(ctx context.Context, artistID int) (*db.ArtistInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var artistInfo db.ArtistInfo
	if err := a.db.Find(&artistInfo, "id=?", artistID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("find artist info in db: %w", err)
	}

	if artistInfo.ID == 0 {
		a.enqueueRefresh(artistID)
		return nil, nil
	}
	if a.now().Sub(artistInfo.UpdatedAt) > keepFor {
		a.enqueueRefresh(artistID)
	}
	return &artistInfo, nil
}

func (a *ArtistInfoCache) enqueueRefresh(artistID int) bool {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.stopped {
		return false
	}
	if _, ok := a.queued[artistID]; ok {
		return false
	}
	if until, ok := a.failedUntil[artistID]; ok {
		if now.Before(until) {
			return false
		}
		delete(a.failedUntil, artistID)
	}

	select {
	case a.queue <- artistID:
		a.queued[artistID] = struct{}{}
		return true
	default:
		return false
	}
}

func (a *ArtistInfoCache) refreshOne(ctx context.Context, artistID int) {
	failed := false
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.queued, artistID)
		if !failed {
			delete(a.failedUntil, artistID)
			return
		}
		if ctx.Err() != nil {
			return
		}
		now := a.now()
		if len(a.failedUntil) >= maxBackoffEntries {
			for id, until := range a.failedUntil {
				if !now.Before(until) {
					delete(a.failedUntil, id)
				}
			}
			if len(a.failedUntil) >= maxBackoffEntries {
				clear(a.failedUntil)
			}
		}
		a.failedUntil[artistID] = now.Add(asyncFailureBackoff)
	}()

	var artist db.Artist
	if err := a.db.Find(&artist, "id=?", artistID).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			log.Printf("error finding artist %d for async info refresh: %v", artistID, err)
		}
		failed = true
		return
	}
	if artist.Name == "" {
		failed = true
		return
	}

	lookupCtx, cancel := context.WithTimeout(ctx, asyncLookupTimeout)
	defer cancel()
	if _, err := a.lookupShared(lookupCtx, &artist); err != nil {
		if ctx.Err() == nil {
			log.Printf("error refreshing artist info for %q: %v", artist.Name, err)
			failed = true
		}
	}
}

// lookupShared runs Lookup for the artist unless its info is already fresh, sharing one
// upstream lookup between concurrent callers.
func (a *ArtistInfoCache) lookupShared(ctx context.Context, artist *db.Artist) (*db.ArtistInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := a.sf.DoChan(strconv.Itoa(artist.ID), func() (any, error) {
		var current db.ArtistInfo
		if err := a.db.Find(&current, "id=?", artist.ID).Error; err == nil &&
			current.ID != 0 && a.now().Sub(current.UpdatedAt) <= keepFor {
			return &current, nil
		}
		return a.Lookup(ctx, artist)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		cp := *res.Val.(*db.ArtistInfo)
		return &cp, nil
	}
}

func (a *ArtistInfoCache) GetOrLookup(ctx context.Context, artistID int) (*db.ArtistInfo, error) {
	var artist db.Artist
	if err := a.db.Find(&artist, "id=?", artistID).Error; err != nil {
		return nil, fmt.Errorf("find artist in db: %w", err)
	}
	if artist.Name == "" {
		return nil, fmt.Errorf("no metadata to look up")
	}

	var artistInfo db.ArtistInfo
	if err := a.db.Find(&artistInfo, "id=?", artistID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("find artist info in db: %w", err)
	}

	if artistInfo.ID == 0 || a.now().Sub(artistInfo.UpdatedAt) > keepFor {
		return a.lookupShared(ctx, &artist)
	}

	return &artistInfo, nil
}

func (a *ArtistInfoCache) Get(ctx context.Context, artistID int) (*db.ArtistInfo, error) {
	var artistInfo db.ArtistInfo
	if err := a.db.Find(&artistInfo, "id=?", artistID).Error; err != nil {
		return nil, fmt.Errorf("find artist info in db: %w", err)
	}
	return &artistInfo, nil
}

func (a *ArtistInfoCache) Lookup(ctx context.Context, artist *db.Artist) (*db.ArtistInfo, error) {
	var artistInfo db.ArtistInfo
	if err := a.db.Find(&artistInfo, "id=?", artist.ID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("find artist info: %w", err)
	}
	artistInfo.ID = artist.ID

	// lastfm is best-effort. without an api key these calls fail, but we can still resolve
	// similar artists from musicbrainz using the artist's tag-scanned mbid. only overwrite
	// fields when we actually have new data, so a transient failure can't blank the cached row
	info, err := a.lastfmClient.ArtistGetInfo(artist.Name)
	if err != nil {
		log.Printf("error getting lastfm artist info for %q: %v", artist.Name, err)
		// non-fatal
	}

	if info.URL != "" {
		artistInfo.LastFMURL = info.URL
	}

	mbid := cmp.Or(artist.MusicBrainzID, info.MBID, artistInfo.MusicBrainzID)

	artistInfo.MusicBrainzID = mbid

	var lastFMSimilar []string
	for _, sim := range info.Similar.Artists {
		lastFMSimilar = append(lastFMSimilar, sim.Name)
	}
	if len(lastFMSimilar) > 0 {
		artistInfo.SetLastFMSimilarArtists(lastFMSimilar)
	}

	if mbArtist := musicBrainzArtist(ctx, a.mbClient, mbid); mbArtist != nil {
		setMusicBrainzInfo(&artistInfo, mbArtist)

		related, err := musicBrainzRelatedArtists(ctx, a.mbClient, mbArtist)
		if err != nil {
			log.Printf("error fetching musicbrainz related artists for %s: %v", mbid, err)
			// non-fatal
		}
		if len(related) > 0 {
			artistInfo.SetMusicBrainzRelatedArtists(related)
		}
	}

	var image string
	for _, img := range info.Image {
		if img.Text != "" && !strings.Contains(img.Text, "2a96cbd8b46e442fc41c2b86b821562f") {
			image = img.Text
		}
	}
	if image == "" {
		image = lastFMArtistImage(a.lastfmClient, info.URL)
	}
	if image != "" {
		artistInfo.ImageURL = image
	}

	if tracks := lastFMTopTracks(a.lastfmClient, artist.Name); len(tracks) > 0 {
		artistInfo.SetLastFMTopTracks(tracks)
	}

	if err := a.db.Transaction(func(tx *db.DB) error {
		return saveInfo(tx, &artistInfo, info.Bio.Summary)
	}); err != nil {
		return nil, fmt.Errorf("save upstream info: %w", err)
	}

	return &artistInfo, nil
}

// saveInfo saves what a lookup found. the biography is taken from the db again, as an admin may
// have written one since the lookup started.
func saveInfo(tx *db.DB, artistInfo *db.ArtistInfo, lastFMBiography string) error {
	var current db.ArtistInfo
	if err := tx.Find(&current, "id=?", artistInfo.ID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("find current artist info: %w", err)
	}
	artistInfo.Manual = current.Manual
	artistInfo.LastFMBiography = current.LastFMBiography
	if !current.Manual && lastFMBiography != "" {
		artistInfo.LastFMBiography = lastFMBiography
	}
	return tx.Save(artistInfo).Error
}

// SetManualBiography stores a biography that lookups never replace. an empty one hands the
// artist back to Last.fm, which is asked again the next time someone views the artist.
func SetManualBiography(dbc *db.DB, artistID int, biography string) error {
	return dbc.Transaction(func(tx *db.DB) error {
		var info db.ArtistInfo
		if err := tx.Find(&info, "id=?", artistID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("find artist info: %w", err)
		}
		switch {
		case biography == "" && !info.Manual:
			return nil
		case biography == "":
			return tx.Model(&info).UpdateColumns(map[string]any{
				"last_fm_biography": "", "manual": false, "updated_at": time.Unix(0, 0),
			}).Error
		case info.ID == 0:
			// expired from the start, so that the rest of the info still gets looked up
			return tx.Create(&db.ArtistInfo{
				ID: artistID, LastFMBiography: biography, Manual: true, UpdatedAt: time.Unix(0, 0),
			}).Error
		default:
			return tx.Model(&info).UpdateColumns(map[string]any{
				"last_fm_biography": biography, "manual": true,
			}).Error
		}
	})
}

func (a *ArtistInfoCache) Refresh() error {
	return a.RefreshContext(context.Background())
}

func (a *ArtistInfoCache) RefreshContext(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		q := a.db.
			Where("artist_infos.id IS NULL OR artist_infos.updated_at<?", a.now().Add(-keepFor)).
			Joins("LEFT JOIN artist_infos ON artist_infos.id=artists.id").
			Limit(1)

		var artist db.Artist
		if err := q.Find(&artist).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("finding non cached artist: %w", err)
		}

		if artist.ID == 0 {
			return nil
		}

		lookupCtx, cancel := context.WithTimeout(ctx, asyncLookupTimeout)
		_, err := a.lookupShared(lookupCtx, &artist)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("error looking up non cached artist %q: %v", artist.Name, err)
			continue
		}

		log.Printf("cached artist info for %q", artist.Name)
	}
}

func Biography(info *db.ArtistInfo) string {
	if info.Manual {
		return info.LastFMBiography
	}

	var mbParts []string
	if d := info.MusicBrainzDisambiguation; d != "" {
		mbParts = append(mbParts, d)
	}
	if info.MusicBrainzArea != "" {
		mbParts = append(mbParts, "from "+info.MusicBrainzArea)
	}
	if span := lifeSpan(info); span != "" {
		mbParts = append(mbParts, span)
	}

	var mbInfo string
	if len(mbParts) > 0 {
		mbInfo = upperFirst(strings.Join(mbParts, ", ") + ".")
	}

	lastFMBio := lastfm.CleanText(info.LastFMBiography)
	// A Wikipedia-backed summary already includes formation details.
	if lastFMBio != "" && strings.Contains(info.LastFMBiography, "Read more on Wikipedia</a>") {
		return lastFMBio
	}

	switch {
	case mbInfo != "" && lastFMBio != "":
		return mbInfo + "\n\n" + lastFMBio
	case mbInfo != "":
		return mbInfo
	default:
		return lastFMBio
	}
}

func lastFMArtistImage(client *lastfm.Client, url string) string {
	if url == "" {
		return ""
	}
	image, err := client.StealArtistImage(url)
	if err != nil {
		log.Printf("error stealing lastfm artist image: %v", err)
		return ""
	}
	return image
}

func lastFMTopTracks(client *lastfm.Client, name string) []string {
	topTracks, err := client.ArtistGetTopTracks(name)
	if err != nil {
		log.Printf("error getting lastfm top tracks for %q: %v", name, err)
		return nil
	}

	names := make([]string, 0, len(topTracks.Tracks))
	for _, tr := range topTracks.Tracks {
		names = append(names, tr.Name)
	}
	return names
}

func musicBrainzArtist(ctx context.Context, mbClient *musicbrainz.Client, mbid string) *musicbrainz.Artist {
	if mbClient == nil || mbid == "" {
		return nil
	}
	artist, err := mbClient.GetArtist(ctx, mbid, "artist-rels")
	if err != nil {
		log.Printf("error fetching musicbrainz artist %s: %v", mbid, err)
		return nil
	}
	return artist
}

func musicBrainzRelatedArtists(ctx context.Context, mbClient *musicbrainz.Client, artist *musicbrainz.Artist) ([]string, error) {
	seen := map[string]struct{}{artist.ID: {}}
	return walkMusicBrainzRelatedArtists(ctx, mbClient, artist, seen, 0)
}

func walkMusicBrainzRelatedArtists(ctx context.Context, mbClient *musicbrainz.Client, artist *musicbrainz.Artist, seen map[string]struct{}, depth int) ([]string, error) {
	const maxDepth = 1

	var out []string
	for _, rel := range artist.Relations {
		if rel.TargetType != "artist" {
			continue
		}
		if rel.TypeID != musicbrainz.LinkTypeIDIsPerson && rel.TypeID != musicbrainz.LinkTypeIDMemberOfBand {
			continue
		}
		target := rel.Artist
		if _, ok := seen[target.ID]; ok {
			continue
		}
		seen[target.ID] = struct{}{}

		out = append(out, target.Name)
		if rel.Direction == musicbrainz.DirectionBackward && depth < maxDepth {
			sub, err := mbClient.GetArtist(ctx, target.ID, "artist-rels")
			if err != nil {
				return nil, fmt.Errorf("fetch %s: %w", target.ID, err)
			}
			rels, err := walkMusicBrainzRelatedArtists(ctx, mbClient, sub, seen, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, rels...)
		}
	}
	return out, nil
}

func setMusicBrainzInfo(info *db.ArtistInfo, artist *musicbrainz.Artist) {
	info.MusicBrainzType = artist.Type
	info.MusicBrainzDisambiguation = artist.Disambiguation
	info.MusicBrainzBeginDate = artist.LifeSpan.Begin

	info.MusicBrainzEndDate = ""
	if artist.LifeSpan.Ended {
		info.MusicBrainzEndDate = artist.LifeSpan.End
	}

	info.MusicBrainzArea = ""
	switch {
	case artist.BeginArea != nil:
		info.MusicBrainzArea = artist.BeginArea.Name
	case artist.Area != nil:
		info.MusicBrainzArea = artist.Area.Name
	}
}

func lifeSpan(info *db.ArtistInfo) string {
	begin, end := year(info.MusicBrainzBeginDate), year(info.MusicBrainzEndDate)
	person := info.MusicBrainzType == "Person"
	switch {
	case person && begin != "" && end != "":
		return "born " + begin + ", died " + end
	case person && begin != "":
		return "born " + begin
	case person && end != "":
		return "died " + end
	case begin != "" && end != "":
		return "active " + begin + "–" + end
	case begin != "":
		return "formed " + begin
	case end != "":
		return "disbanded " + end
	default:
		return ""
	}
}

func year(date string) string {
	if len(date) < 4 {
		return ""
	}
	return date[:4]
}

func upperFirst(s string) string {
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

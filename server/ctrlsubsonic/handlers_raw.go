package ctrlsubsonic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/jpeg"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/djherbis/times"
	"github.com/jinzhu/gorm"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/fileutil"
	"go.senan.xyz/gonic/imageutil"
	"go.senan.xyz/gonic/infocache/artistinfocache"
	"go.senan.xyz/gonic/playlist"
	"go.senan.xyz/gonic/server/ctrlsubsonic/params"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specidpaths"
	"go.senan.xyz/gonic/tags"
	"go.senan.xyz/gonic/transcode"
)

// "raw" handlers are ones that don't always return a spec response.
// it could be a file, stream, etc. so you must either
//   a) write to response writer
//   b) return a non-nil spec.Response
//  _but not both_

const (
	coverDefaultSize = 600
	coverMaxSize     = 2048
)

func (c *Controller) ServeGetCoverArt(w http.ResponseWriter, r *http.Request) *spec.Response {
	params := r.Context().Value(CtxParams).(params.Params)
	id, err := params.GetID("id")
	if err != nil {
		return spec.NewError(10, "please provide an `id` parameter")
	}

	size := params.GetOrInt("size", coverDefaultSize)
	if size <= 0 {
		return spec.NewError(0, "invalid size")
	}
	size = min(size, coverMaxSize)

	user := r.Context().Value(CtxUser).(*db.User)
	sourcePath, openCover, err := coverFor(c.dbc, c.artistInfoCache, c.playlistStore, c.tagReader, user.ID, id)
	if errors.Is(err, errCoverForbidden) {
		return spec.NewError(50, "not allowed to read cover %q: %v", id, err)
	}
	if err != nil {
		return spec.NewError(70, "couldn't find cover %q: %v", id, err)
	}

	var sourceChanged time.Time
	if sourcePath != "" {
		ts, err := times.Stat(sourcePath)
		if err != nil {
			return spec.NewError(70, "couldn't find cover %q: %v", id, err)
		}
		sourceChanged = ts.ModTime()
		if ts.HasChangeTime() && ts.ChangeTime().After(sourceChanged) {
			sourceChanged = ts.ChangeTime()
		}
	}

	c.coverCache.RLock()
	defer c.coverCache.RUnlock()

	cachePath, err := fileutil.SafeJoin(c.coverCache.Path(), fmt.Sprintf("%s-%d%s", id, size, coverCacheExt))
	if err != nil {
		return spec.NewError(0, "bad cover id %q: %v", id, err)
	}

	if info, ok := cachedCoverInfo(cachePath, sourceChanged); ok {
		touchCachedCover(cachePath, info, time.Now())
	} else {
		// concurrent requests for the same uncached cover share one decode, resize, and write
		v, _, _ := c.coverRender.Do(cachePath, func() (any, error) {
			if _, ok := cachedCoverInfo(cachePath, sourceChanged); ok {
				return (*spec.Response)(nil), nil
			}
			return renderCover(c.coverCache.Path(), cachePath, id, size, openCover), nil
		})
		if errResp := v.(*spec.Response); errResp != nil {
			return errResp
		}
	}

	file, err := os.Open(cachePath) //nolint:gosec // cachePath is contained to the cover cache dir via fileutil.SafeJoin
	if err != nil {
		return spec.NewError(0, "opening cached cover %q: %v", id, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return spec.NewError(0, "stat cached cover %q: %v", id, err)
	}

	w.Header().Set("Cache-Control", "public, max-age=1209600")
	w.Header().Set("ETag", coverETag(id, size, sourceChanged, info.Size()))
	// last modified is the source's, not the cache file's, so LRU touches don't change it.
	// a zero sourceChanged omits the header and leaves revalidation to the etag
	http.ServeContent(w, r, filepath.Base(cachePath), sourceChanged, file)
	return nil
}

// coverTouchInterval is how stale a cached cover's mtime may get before a hit refreshes it
const coverTouchInterval = 10 * time.Minute

// touchCachedCover bumps the mtime of a cache hit for LRU eviction, at most once per
// coverTouchInterval to save disk writes. cover responses' validators never depend on the
// cache file's mtime, so a touch can't break conditional requests
func touchCachedCover(cachePath string, info os.FileInfo, now time.Time) {
	if now.Sub(info.ModTime()) > coverTouchInterval {
		_ = os.Chtimes(cachePath, now, now)
	}
}

// renderCover decodes the cover, shrinks it to fit size, and atomically writes it to cachePath.
// it returns a non-nil response on error.
func renderCover(cacheDir, cachePath string, id specid.ID, size int, openCover func() (io.ReadCloser, error)) *spec.Response {
	reader, err := openCover()
	if err != nil {
		return spec.NewError(70, "couldn't find cover %q: %v", id, err)
	}
	defer reader.Close()

	img, err := imageutil.DecodeLimit(reader, 4096*4096)
	if err != nil {
		return spec.NewError(0, "decode for cover %q: %v", id, err)
	}

	// don't upscale. a smaller source is still cached under the requested size, so later
	// requests for that size hit the cache instead of decoding the source again
	if size < max(img.Bounds().Dx(), img.Bounds().Dy()) {
		img = imageutil.Fit(img, size)
	}

	if err := writeCoverAtomic(cacheDir, cachePath, img); err != nil {
		return spec.NewError(0, "saving cover %q: %v", id, err)
	}
	return nil
}

// writeCoverAtomic encodes img to a temp file in cacheDir then renames it to cachePath, so
// readers never see a partially written cover
func writeCoverAtomic(cacheDir, cachePath string, img image.Image) error {
	tmp, err := os.CreateTemp(cacheDir, ".cover-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	if err := errors.Join(coverCacheEncode(tmp, img), tmp.Close()); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := os.Rename(tmp.Name(), cachePath); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("rename temp file: %w", err)
	}
	return nil
}

// coverETag is a strong validator for a cached cover. it changes when the source changes, and
// when the cached file is re-rendered with a different encoding
func coverETag(id specid.ID, size int, sourceChanged time.Time, cachedSize int64) string {
	h := fnv.New64a()
	fmt.Fprintf(h, "%s:%d:%d:%d", id, size, sourceChanged.UnixNano(), cachedSize)
	return fmt.Sprintf(`"%016x"`, h.Sum64())
}

const coverCacheExt = ".jpeg"

// must match coverCacheExt
func coverCacheEncode(w io.Writer, img image.Image) error {
	return jpeg.Encode(w, img, &jpeg.Options{Quality: 82})
}

func cachedCoverInfo(cachePath string, sourceChanged time.Time) (os.FileInfo, bool) {
	info, err := os.Stat(cachePath) //nolint:gosec // cachePath is contained to the cover cache dir via fileutil.SafeJoin
	if err != nil || info.ModTime().Before(sourceChanged) {
		return nil, false
	}
	return info, true
}

var (
	errCoverNotFound  = errors.New("could not find a cover with that id")
	errCoverEmpty     = errors.New("no cover found")
	errCoverForbidden = errors.New("forbidden")
)

// TODO: can we use specidpaths.Locate here?
func coverFor(dbc *db.DB, artistInfoCache *artistinfocache.ArtistInfoCache, playlistStore *playlist.Store, tagReader tags.Reader, userID int, id specid.ID) (string, func() (io.ReadCloser, error), error) {
	var path string
	var err error
	switch id.Type {
	case specid.Artist:
		return "", func() (io.ReadCloser, error) { return coverForArtist(artistInfoCache, id.Value) }, nil
	case specid.Track:
		path, err = coverPathForTrack(dbc, id.Value)
		return path, func() (io.ReadCloser, error) { return coverForTrack(tagReader, path) }, err
	case specid.Album:
		path, err = coverPathForAlbum(dbc, id.Value)
	case specid.Podcast:
		path, err = coverPathForPodcast(dbc, id.Value)
	case specid.PodcastEpisode:
		path, err = coverPathForPodcastEpisode(dbc, id.Value)
	case specid.Playlist:
		path, err = coverPathForPlaylist(playlistStore, userID, id)
	default:
		return "", nil, errCoverNotFound
	}
	return path, func() (io.ReadCloser, error) { return os.Open(path) }, err //nolint:gosec // path is from db, populated by scanner, or validated via SafeJoin
}

func coverPathForAlbum(dbc *db.DB, id int) (string, error) {
	var folder db.Album
	err := dbc.DB.
		Select("id, root_dir, left_path, right_path, cover").
		First(&folder, id).
		Error
	if err != nil {
		return "", fmt.Errorf("select album: %w", err)
	}
	if folder.Cover == "" {
		return "", errCoverEmpty
	}
	return filepath.Join(folder.RootDir, folder.LeftPath, folder.RightPath, folder.Cover), nil
}

func coverForArtist(artistInfoCache *artistinfocache.ArtistInfoCache, id int) (io.ReadCloser, error) {
	info, err := artistInfoCache.Get(context.Background(), id)
	if err != nil {
		return nil, fmt.Errorf("get artist info from cache: %w", err)
	}
	if info.ImageURL == "" {
		return nil, fmt.Errorf("%w: cache miss", errCoverEmpty)
	}
	resp, err := http.Get(info.ImageURL) //nolint:gosec // url comes from trusted lastfm artist info cache
	if err != nil {
		return nil, fmt.Errorf("req image from lastfm: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("req image from lastfm: bad status %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func coverPathForPodcast(dbc *db.DB, id int) (string, error) {
	var podcast db.Podcast
	err := dbc.
		First(&podcast, id).
		Error
	if err != nil {
		return "", fmt.Errorf("select podcast: %w", err)
	}
	if podcast.Image == "" {
		return "", errCoverEmpty
	}
	return filepath.Join(podcast.RootDir, podcast.Image), nil
}

func coverPathForPodcastEpisode(dbc *db.DB, id int) (string, error) {
	var pe db.PodcastEpisode
	err := dbc.
		Preload("Podcast").
		First(&pe, id).
		Error
	if err != nil {
		return "", fmt.Errorf("select episode: %w", err)
	}
	if pe.Podcast == nil || pe.Podcast.Image == "" {
		return "", errCoverEmpty
	}
	return filepath.Join(pe.Podcast.RootDir, pe.Podcast.Image), nil
}

func coverPathForTrack(dbc *db.DB, id int) (string, error) {
	var tr db.Track
	err := dbc.
		Preload("Album").
		First(&tr, id).
		Error
	if err != nil {
		return "", fmt.Errorf("select track: %w", err)
	}
	return tr.AbsPath(), nil
}

func coverForTrack(tagReader tags.Reader, absPath string) (io.ReadCloser, error) {
	cover, err := tagReader.ReadCover(absPath)
	if err != nil {
		return nil, fmt.Errorf("read cover: %w", err)
	}
	if len(cover) == 0 {
		return nil, errCoverEmpty
	}

	return io.NopCloser(bytes.NewReader(cover)), nil
}

func coverPathForPlaylist(playlistStore *playlist.Store, userID int, id specid.ID) (string, error) {
	pl, err := playlistStore.Read(playlistIDDecode(id))
	if err != nil {
		return "", fmt.Errorf("read playlist: %w", err)
	}
	if pl.UserID != userID && !pl.IsPublic {
		return "", fmt.Errorf("%w: playlist belongs to another user", errCoverForbidden)
	}
	if pl.CoverPath == "" {
		return "", errCoverEmpty
	}
	return pl.CoverPath, nil
}

func (c *Controller) ServeStream(w http.ResponseWriter, r *http.Request) *spec.Response {
	params := r.Context().Value(CtxParams).(params.Params)
	user := r.Context().Value(CtxUser).(*db.User)
	urlPath := r.URL.Path
	id, err := params.GetID("id")
	if err != nil {
		return spec.NewError(10, "please provide an `id` parameter")
	}

	file, err := specidpaths.Locate(c.dbc, id)
	if err != nil {
		return spec.NewError(0, "error looking up id %s: %v", id, err)
	}

	audioFile, ok := file.(db.AudioFile)
	if !ok {
		return spec.NewError(0, "type of id does not contain audio")
	}

	maxBitRate, _ := params.GetInt("maxBitRate")
	format, _ := params.Get("format")
	timeOffset, _ := params.GetInt("timeOffset")
	estimateLength := params.GetOrBool("estimateContentLength", false)

	client, _ := params.Get("c")

	if format == "raw" || urlPath == "/download" {
		log.Printf("serving raw file %q for user %q client %q", audioFile.AudioFilename(), user.Name, client)
		http.ServeFile(w, r, file.AbsPath()) //nolint:gosec // path is from db, populated by scanner
		return nil
	}

	if maxBitRate >= audioFile.AudioBitrate() {
		log.Printf("serving raw file %q for user %q client %q, requested max bitrate %d is greater or equal to %d", audioFile.AudioFilename(), user.Name, client, maxBitRate, audioFile.AudioBitrate())
		http.ServeFile(w, r, file.AbsPath()) //nolint:gosec // path is from db, populated by scanner
		return nil
	}

	profile, clientChose, ok, err := streamBaseProfile(c.dbc, user.ID, client, format, maxBitRate)
	if err != nil {
		return spec.NewError(0, "couldn't pick profile: %v", err)
	}
	if !ok {
		log.Printf("serving raw file %q for user %q client %q, no matching profile for format %q", audioFile.AudioFilename(), user.Name, client, format)
		http.ServeFile(w, r, file.AbsPath()) //nolint:gosec // path is from db, populated by scanner
		return nil
	}

	// maxBitRate is the target when the client picked the profile, otherwise a cap
	if maxBitRate > 0 && (clientChose || int(profile.BitRate()) > maxBitRate) {
		profile = transcode.WithBitrate(profile, transcode.BitRate(maxBitRate))
	}
	if timeOffset > 0 {
		profile = transcode.WithSeek(profile, time.Second*time.Duration(timeOffset))
	}

	w.Header().Set("Content-Type", profile.MIME())

	if ct, ok := c.transcoder.(*transcode.CachingTranscoder); ok {
		path, release, err := ct.CachedPath(profile, file.AbsPath())
		if err != nil {
			return spec.NewError(0, "check transcode cache: %v", err)
		}
		if path != "" {
			defer release()
			log.Printf("serving cached transcode of %q to %q at bitrate %d for user %q client %q", audioFile.AudioFilename(), profile.MIME(), profile.BitRate(), user.Name, client)
			http.ServeFile(w, r, path) //nolint:gosec // path is a cache filename derived from an md5 key
			return nil
		}
	}

	log.Printf("transcoding %q to %q at bitrate %d for user %q client %q", audioFile.AudioFilename(), profile.MIME(), profile.BitRate(), user.Name, client)

	var out io.Writer = w
	if estimateLength {
		if rem := audioFile.AudioLength() - timeOffset; rem > 0 {
			size := transcode.EstimateSize(profile, time.Second*time.Duration(rem))
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
			out = &sizedWriter{w: w, size: size}
		}
	}

	if err := c.transcoder.Transcode(r.Context(), profile, file.AbsPath(), out); err != nil && !errors.Is(err, transcode.ErrFFmpegKilled) && !errors.Is(err, context.Canceled) {
		return spec.NewError(0, "error transcoding: %v", err)
	}

	if sw, ok := out.(*sizedWriter); ok {
		if err := sw.pad(); err != nil {
			return spec.NewError(0, "error padding stream: %v", err)
		}
	}

	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

func (c *Controller) ServeGetAvatar(w http.ResponseWriter, r *http.Request) *spec.Response {
	params := r.Context().Value(CtxParams).(params.Params)
	user := r.Context().Value(CtxUser).(*db.User)
	username, err := params.Get("username")
	if err != nil {
		return spec.NewError(10, "please provide an `username` parameter")
	}
	reqUser, err := c.dbc.GetUserByName(username)
	if err != nil {
		return spec.NewError(0, "error finding user: %v", err)
	}
	if reqUser == nil {
		return spec.NewError(70, "couldn't find a user with that name")
	}
	if (user.ID != reqUser.ID) && !user.IsAdmin {
		return spec.NewError(50, "user not admin")
	}
	http.ServeContent(w, r, "", time.Now(), bytes.NewReader(reqUser.Avatar))
	return nil
}

//nolint:gochecknoglobals
var defaultFormat = transcode.Opus

func streamBaseProfile(dbc *db.DB, userID int, client string, format string, maxBitRate int) (transcode.Profile, bool, bool, error) {
	prefName, prefProfile, err := streamGetTranscodePreference(dbc, userID, client)
	if err != nil {
		return transcode.Profile{}, false, false, err
	}

	// per-client override wins if it matches the client's format (or no format was requested)
	if prefName != "" && (format == "" || prefProfile.Suffix() == format) {
		return prefProfile, false, true, nil
	}

	// user configured format defaults. only consulted when the client requested a specific format
	if format != "" {
		var formatPrefs []*db.TranscodeFormatPreference
		if err := dbc.Where("user_id=?", userID).Order("created_at").Find(&formatPrefs).Error; err != nil {
			return transcode.Profile{}, false, false, fmt.Errorf("find format prefs: %w", err)
		}
		for _, fp := range formatPrefs {
			p, found := transcode.UserProfiles[fp.Profile]
			if !found {
				return transcode.Profile{}, false, false, fmt.Errorf("unknown transcode user profile %q", fp.Profile)
			}
			if p.Suffix() == format {
				return p, true, true, nil
			}
		}

		// hardcoded fallback for formats the user didn't configure
		defaults := []transcode.Profile{transcode.Opus, transcode.MP3}
		for _, p := range defaults {
			if p.Suffix() == format {
				return p, true, true, nil
			}
		}
	}

	if maxBitRate > 0 {
		return defaultFormat, true, true, nil
	}

	return transcode.Profile{}, false, false, nil
}

func streamGetTranscodePreference(dbc *db.DB, userID int, client string) (string, transcode.Profile, error) {
	var pref db.TranscodePreference
	err := dbc.
		Where("user_id=?", userID).
		Where("client COLLATE NOCASE IN (?)", []string{"*", client}).
		Order("client DESC"). // ensure "*" is last if it's there
		First(&pref).
		Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", transcode.Profile{}, nil
	}
	if err != nil {
		return "", transcode.Profile{}, fmt.Errorf("find transcode preference: %w", err)
	}
	profile, ok := transcode.UserProfiles[pref.Profile]
	if !ok {
		return "", transcode.Profile{}, fmt.Errorf("unknown transcode user profile %q", pref.Profile)
	}
	return pref.Profile, profile, nil
}

func streamGetTranscodeMeta(dbc *db.DB, userID int, client string) spec.TranscodeMeta {
	prefName, profile, err := streamGetTranscodePreference(dbc, userID, client)
	if err != nil || prefName == "" {
		return spec.TranscodeMeta{}
	}
	return spec.TranscodeMeta{
		TranscodedContentType: profile.MIME(),
		TranscodedSuffix:      profile.Suffix(),
	}
}

type sizedWriter struct {
	w       io.Writer
	size    int64
	written int64
}

func (sw *sizedWriter) Write(p []byte) (int, error) {
	keep := p
	if rem := sw.size - sw.written; int64(len(keep)) > rem {
		keep = keep[:max(rem, 0)]
	}
	n, err := sw.w.Write(keep)
	sw.written += int64(n)
	if err != nil {
		return n, err
	}
	return len(p), nil
}

func (sw *sizedWriter) pad() error {
	if sw.written >= sw.size {
		return nil
	}
	_, err := io.CopyN(sw.w, zeroReader{}, sw.size-sw.written)
	return err
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

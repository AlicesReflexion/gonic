package ctrlsubsonic

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/jinzhu/gorm"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/scanner"
	"go.senan.xyz/gonic/server/ctrlsubsonic/params"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
)

// https://opensubsonic.github.io/docs/extensions/albumfiles/

const (
	// maxAlbumFiles caps how many files a single getAlbumFiles call lists
	maxAlbumFiles = 50
	// maxAlbumFileDepth is how many directories deep below the album directory files may be.
	// files in the album directory itself are depth 0
	maxAlbumFileDepth = 3
	// maxAlbumFileDirs caps how many directories a single getAlbumFiles call reads, so a
	// pathological directory tree can't cause unbounded work
	maxAlbumFileDirs = 100

	albumFileKeyDomain = "album-files-v1"
)

var (
	// errAlbumFileNotFound covers a missing album or file, and any path refused by policy
	errAlbumFileNotFound = errors.New("album file not found")
	// errAlbumFileUnsafe is a path that is a symlink, the wrong kind of file, or changed while being opened
	errAlbumFileUnsafe = errors.New("album file path is not a plain file or directory")
	// errAlbumNotAllowed is an album whose music directory is no longer configured, though its
	// rows may linger in the db until the next scan cleans them
	errAlbumNotAllowed = errors.New("album is not in a configured music directory")
)

// isExpectedAlbumFileErr reports whether err is an ordinary refusal or a missing path, as
// opposed to an I/O or permission problem an operator should hear about
func isExpectedAlbumFileErr(err error) bool {
	return errors.Is(err, errAlbumFileNotFound) ||
		errors.Is(err, errAlbumFileUnsafe) ||
		errors.Is(err, errAlbumNotAllowed) ||
		errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOTDIR)
}

// DeriveAlbumFileKey derives the key used to sign album file tokens from the session key,
// with domain separation so the two keys are never interchangeable
func DeriveAlbumFileKey(sessKey []byte) []byte {
	mac := hmac.New(sha256.New, sessKey)
	mac.Write([]byte(albumFileKeyDomain))
	return mac.Sum(nil)
}

func (c *Controller) getAlbumFileKey() ([]byte, error) {
	if len(c.albumFileKey) == 0 {
		return nil, errors.New("album file key not configured")
	}
	return c.albumFileKey, nil
}

// albumFilesEnabled reports whether the extension is turned on, which it is unless the
// album_files_disabled setting is "true"
func (c *Controller) albumFilesEnabled() (bool, error) {
	v, err := c.dbc.GetSetting(db.AlbumFilesDisabled)
	if err != nil {
		return false, fmt.Errorf("get album files setting: %w", err)
	}
	return v != "true", nil
}

// checkAlbumFilesEnabled returns an error response if the extension is turned off
func (c *Controller) checkAlbumFilesEnabled() *spec.Response {
	enabled, err := c.albumFilesEnabled()
	if err != nil {
		return spec.NewError(0, "error getting album files setting: %v", err)
	}
	if !enabled {
		return spec.NewError(50, "album files are disabled")
	}
	return nil
}

func (c *Controller) ServeGetAlbumFiles(r *http.Request) *spec.Response {
	if resp := c.checkAlbumFilesEnabled(); resp != nil {
		return resp
	}

	params := r.Context().Value(CtxParams).(params.Params)
	rawID, err := params.Get("id")
	if err != nil || rawID == "" {
		return spec.NewError(10, "please provide an album `id` parameter")
	}
	id, err := specid.New(rawID)
	if err != nil || id.Type != specid.Album {
		return spec.NewError(70, "couldn't find an album with that id")
	}
	key, err := c.getAlbumFileKey()
	if err != nil {
		return spec.NewError(0, "error getting album file key: %v", err)
	}

	af, err := c.loadAlbumFilesDir(id.Value)
	if errors.Is(err, errAlbumFileNotFound) || errors.Is(err, errAlbumNotAllowed) {
		return spec.NewError(70, "couldn't find an album with that id")
	}
	if err != nil {
		log.Printf("error loading album files: %v", err)
		return spec.NewError(0, "error loading album: %v", err)
	}
	files, err := af.list()
	if err != nil {
		log.Printf("error listing files of album %d: %v", af.album.ID, err)
		return spec.NewError(0, "error listing album files")
	}

	sub := spec.NewResponse()
	sub.AlbumFiles = spec.NewAlbumFiles()
	for _, f := range files {
		f.Token = encodeAlbumFileToken(key, af.album.ID, f.Name)
		sub.AlbumFiles.Files = append(sub.AlbumFiles.Files, f)
	}
	return sub
}

func (c *Controller) ServeDownloadAlbumFile(w http.ResponseWriter, r *http.Request) *spec.Response {
	if resp := c.checkAlbumFilesEnabled(); resp != nil {
		return resp
	}

	params := r.Context().Value(CtxParams).(params.Params)
	token, err := params.Get("token")
	if err != nil || token == "" {
		return spec.NewError(10, "please provide a `token` parameter")
	}
	key, err := c.getAlbumFileKey()
	if err != nil {
		return spec.NewError(0, "error getting album file key: %v", err)
	}

	albumID, relPath, ok := decodeAlbumFileToken(key, token)
	if !ok {
		return spec.NewError(70, "file not found")
	}
	segs, ok := validateRelPath(relPath)
	if !ok {
		return spec.NewError(70, "file not found")
	}

	af, err := c.loadAlbumFilesDir(albumID)
	if errors.Is(err, errAlbumFileNotFound) || errors.Is(err, errAlbumNotAllowed) {
		return spec.NewError(70, "file not found")
	}
	if err != nil {
		log.Printf("error loading album files: %v", err)
		return spec.NewError(0, "error loading album: %v", err)
	}

	f, info, err := af.open(segs)
	if err != nil {
		if !isExpectedAlbumFileErr(err) {
			log.Printf("error opening file %q of album %d: %v", relPath, albumID, err)
		}
		return spec.NewError(70, "file not found")
	}
	defer f.Close()

	name := path.Base(relPath)
	header := w.Header()
	header.Set("Content-Type", albumFileContentType(name))
	header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	header.Set("X-Content-Type-Options", "nosniff")
	// in case a browser renders it anyway, html/svg/xml must never run script on our origin
	header.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	http.ServeContent(w, r, name, info.ModTime(), f)
	return nil
}

// albumFilesDir is an album directory with the context needed to decide which of its files to expose
type albumFilesDir struct {
	album       *db.Album
	albumSegs   []string // the album directory below album.RootDir, split into segments
	dir         string   // the absolute album directory, as the scanner sees it (not symlink resolved)
	scanner     *scanner.Scanner
	isAudio     func(absPath string) bool
	trackStems  map[string]struct{} // lower case track filenames without extension
	childAlbums map[string]struct{} // slash separated paths relative to the album of descendant albums with tracks
}

// albumDir checks the configured root and album path without enumerating any
// tracks or subfolders. Animated artwork only needs the album directory.
func (c *Controller) albumDir(album *db.Album) (*albumFilesDir, error) {
	albumRel := filepath.Join(album.LeftPath, album.RightPath)
	albumSegs, ok := splitOSRelPath(albumRel)
	if album.RootDir == "" || !ok {
		return nil, errAlbumFileNotFound
	}
	if !c.isMusicPath(album.RootDir) {
		// a music directory removed from the config must never serve files, even before a rescan
		return nil, errAlbumNotAllowed
	}
	return &albumFilesDir{
		album:     album,
		albumSegs: albumSegs,
		dir:       filepath.Join(album.RootDir, albumRel),
		scanner:   c.scanner,
		isAudio:   c.isAudioFile,
	}, nil
}

func (c *Controller) loadAlbumFilesDir(albumID int) (*albumFilesDir, error) {
	var album db.Album
	if err := c.dbc.First(&album, albumID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errAlbumFileNotFound
		}
		return nil, fmt.Errorf("find album: %w", err)
	}

	var trackFilenames []string
	if err := c.dbc.Model(&db.Track{}).Where("album_id=?", album.ID).Pluck("filename", &trackFilenames).Error; err != nil {
		return nil, fmt.Errorf("find album tracks: %w", err)
	}
	if len(trackFilenames) == 0 {
		// roots and artist folders are albums in the db too, but only real albums have tracks
		return nil, errAlbumFileNotFound
	}

	af, err := c.albumDir(&album)
	if err != nil {
		return nil, err
	}

	// descendant albums with tracks, as deep as we list, are skipped wherever they are found
	var descendants []struct {
		LeftPath  string
		RightPath string
	}
	if err := c.dbc.Raw(`
		WITH RECURSIVE descendants(id, depth) AS (
			SELECT id, 1 FROM albums WHERE parent_id=? AND id<>parent_id
			UNION ALL
			SELECT albums.id, descendants.depth+1 FROM albums
			JOIN descendants ON albums.parent_id=descendants.id
			WHERE descendants.depth<? AND albums.id<>albums.parent_id
		)
		SELECT COALESCE(albums.left_path, '') AS left_path, COALESCE(albums.right_path, '') AS right_path
		FROM albums
		JOIN descendants ON albums.id=descendants.id
		WHERE EXISTS (SELECT 1 FROM tracks WHERE tracks.album_id=albums.id)`,
		album.ID, maxAlbumFileDepth,
	).Scan(&descendants).Error; err != nil {
		return nil, fmt.Errorf("find descendant albums: %w", err)
	}

	af.trackStems = make(map[string]struct{}, len(trackFilenames))
	af.childAlbums = make(map[string]struct{}, len(descendants))
	for _, name := range trackFilenames {
		af.trackStems[strings.ToLower(fileStem(name))] = struct{}{}
	}
	albumRel := filepath.Join(album.LeftPath, album.RightPath)
	for _, d := range descendants {
		rel, err := filepath.Rel(albumRel, filepath.Join(d.LeftPath, d.RightPath))
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		af.childAlbums[filepath.ToSlash(rel)] = struct{}{}
	}
	return af, nil
}

// isMusicPath reports whether dir is one of the configured music directories
func (c *Controller) isMusicPath(dir string) bool {
	dir = filepath.Clean(dir)
	for _, mp := range c.musicPaths {
		if filepath.Clean(mp.Path) == dir {
			return true
		}
	}
	return false
}

// isAudioFile reports whether absPath is audio, which is served by /stream and /download instead.
// with the ffprobe tag reader, CanRead also matches video containers, so those are filtered too
func (c *Controller) isAudioFile(absPath string) bool {
	if isAudioExt(strings.ToLower(filepath.Ext(absPath))) {
		return true
	}
	return c.tagReader != nil && c.tagReader.CanRead(absPath)
}

// openAlbumRoot opens the album directory as an os.Root. The configured music directory
// (album.RootDir) may itself be a symlink, but every directory below it on the way to the album
// must be a real directory. The music directory and every directory down to the album must also
// not be .gonicignore'd or --exclude-pattern'd, matching what the scanner would index
func (af *albumFilesDir) openAlbumRoot() (*os.Root, error) {
	musicRoot, err := os.OpenRoot(af.album.RootDir)
	if err != nil {
		return nil, err
	}
	defer musicRoot.Close()

	absPath := af.album.RootDir
	if !af.dirPolicyAllowed(musicRoot, ".", absPath) {
		return nil, errAlbumFileNotFound
	}
	var albumInfo os.FileInfo
	for i, seg := range af.albumSegs {
		rel := filepath.Join(af.albumSegs[:i+1]...)
		absPath = filepath.Join(absPath, seg)
		info, err := musicRoot.Lstat(rel)
		if err != nil {
			return nil, err
		}
		if !isPlainKind(info, true) {
			return nil, errAlbumFileUnsafe
		}
		if !af.dirPolicyAllowed(musicRoot, rel, absPath) {
			return nil, errAlbumFileNotFound
		}
		albumInfo = info
	}

	if albumInfo == nil {
		return musicRoot.OpenRoot(".")
	}
	albumRoot, err := musicRoot.OpenRoot(filepath.Join(af.albumSegs...))
	if err != nil {
		return nil, err
	}
	// an ancestor swapped for a symlink after the checks above would land us somewhere else
	info, err := albumRoot.Stat(".")
	if err != nil || !os.SameFile(albumInfo, info) {
		albumRoot.Close()
		return nil, errAlbumFileUnsafe
	}
	return albumRoot, nil
}

// dirPolicyAllowed reports whether the directory at rel inside root (absPath as the scanner sees it)
// is neither ignored with a marker file nor excluded by pattern
func (af *albumFilesDir) dirPolicyAllowed(root *os.Root, rel, absPath string) bool {
	if _, err := root.Lstat(filepath.Join(rel, scanner.IgnoreMarker)); err == nil {
		return false
	}
	return !af.scanner.IsExcluded(absPath)
}

func (af *albumFilesDir) absPath(relPath string) string {
	return filepath.Join(af.dir, filepath.FromSlash(relPath))
}

// dirAllowed reports whether we may descend into the directory at the album relative relPath, which is depth levels below the album
func (af *albumFilesDir) dirAllowed(albumRoot *os.Root, relPath string, depth int) bool {
	if depth > maxAlbumFileDepth || isSystemName(path.Base(relPath)) {
		return false
	}
	if _, ok := af.childAlbums[relPath]; ok {
		return false
	}
	return af.dirPolicyAllowed(albumRoot, filepath.FromSlash(relPath), af.absPath(relPath))
}

// fileAllowed reports whether the file at the album relative relPath, in a directory depth levels below the album, may be exposed
func (af *albumFilesDir) fileAllowed(relPath string, depth int) bool {
	name := path.Base(relPath)
	absPath := af.absPath(relPath)
	if isSystemName(name) || scanner.IsAnimatedCover(name) || af.scanner.IsExcluded(absPath) {
		return false
	}
	ext := strings.ToLower(filepath.Ext(name))
	if ext == ".lrc" {
		return false
	}
	if depth == 0 {
		if af.album.Cover != "" && name == af.album.Cover {
			return false
		}
		if ext == ".txt" {
			if _, ok := af.trackStems[strings.ToLower(fileStem(name))]; ok {
				return false
			}
		}
	}
	return !af.isAudio(absPath)
}

// pathAllowed re-checks every rule from listing for an album relative path split into segments
func (af *albumFilesDir) pathAllowed(albumRoot *os.Root, segs []string) bool {
	for i := range segs[:len(segs)-1] {
		if !af.dirAllowed(albumRoot, path.Join(segs[:i+1]...), i+1) {
			return false
		}
	}
	return af.fileAllowed(path.Join(segs...), len(segs)-1)
}

// open opens the album file at segs for download, re-checking every rule from listing
func (af *albumFilesDir) open(segs []string) (*os.File, os.FileInfo, error) {
	albumRoot, err := af.openAlbumRoot()
	if err != nil {
		return nil, nil, err
	}
	defer albumRoot.Close()

	if !af.pathAllowed(albumRoot, segs) {
		return nil, nil, errAlbumFileNotFound
	}
	return openNoFollow(albumRoot, segs, false)
}

// list walks the album directory breadth first, returning at most maxAlbumFiles files without tokens.
// An album directory that is missing, refused by policy or reached through a symlink has nothing
// to list; any other error opening it is returned. Unexpected errors reading a subdirectory are
// logged and that subdirectory is skipped
func (af *albumFilesDir) list() ([]*spec.AlbumFile, error) {
	albumRoot, err := af.openAlbumRoot()
	if err != nil {
		if isExpectedAlbumFileErr(err) {
			return nil, nil
		}
		return nil, err
	}
	defer albumRoot.Close()

	type queued struct {
		relDir string
		depth  int
	}

	var files []*spec.AlbumFile
	queue := []queued{{relDir: "", depth: 0}}
	dirsRead := 0
	for len(queue) > 0 && len(files) < maxAlbumFiles && dirsRead < maxAlbumFileDirs {
		item := queue[0]
		queue = queue[1:]
		dirsRead++

		entries, err := readAlbumDir(albumRoot, item.relDir)
		if err != nil {
			if !isExpectedAlbumFileErr(err) {
				log.Printf("error reading directory %q of album %d: %v", item.relDir, af.album.ID, err)
			}
			continue
		}
		for _, entry := range entries {
			if len(files) >= maxAlbumFiles {
				break
			}
			if entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			relPath := path.Join(item.relDir, entry.Name())
			if _, ok := validateRelPath(relPath); !ok {
				// download would refuse it, so never hand out a token for it
				continue
			}
			if entry.IsDir() {
				if af.dirAllowed(albumRoot, relPath, item.depth+1) {
					queue = append(queue, queued{relDir: relPath, depth: item.depth + 1})
				}
				continue
			}
			if file := af.listFile(entry, relPath, item.depth); file != nil {
				files = append(files, file)
			}
		}
	}
	return files, nil
}

func (af *albumFilesDir) listFile(entry os.DirEntry, relPath string, depth int) *spec.AlbumFile {
	if !af.fileAllowed(relPath, depth) {
		return nil
	}
	info, err := entry.Info()
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	return &spec.AlbumFile{
		Name:        relPath,
		ContentType: albumFileContentType(entry.Name()),
		Size:        info.Size(),
	}
}

// readAlbumDir reads the directory at the slash separated relDir inside root, sorted by name,
// refusing to traverse or read any symlink
func readAlbumDir(root *os.Root, relDir string) ([]os.DirEntry, error) {
	var segs []string
	if relDir != "" {
		segs = strings.Split(relDir, "/")
	}
	f, _, err := openNoFollow(root, segs, true)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, nil
}

// openNoFollow opens segs inside root, which must be a directory if wantDir, otherwise a regular
// file. Every component is Lstat'ed so no symlink is ever traversed or opened, and the opened file
// must be the same file as the final Lstat, so a component swapped for a symlink in between is refused
func openNoFollow(root *os.Root, segs []string, wantDir bool) (*os.File, os.FileInfo, error) {
	if len(segs) == 0 {
		segs = []string{"."}
	}
	var name string
	var leaf os.FileInfo
	var err error
	for i := range segs {
		name = filepath.Join(segs[:i+1]...)
		leaf, err = root.Lstat(name)
		if err != nil {
			return nil, nil, err
		}
		if !isPlainKind(leaf, i < len(segs)-1 || wantDir) {
			return nil, nil, errAlbumFileUnsafe
		}
	}

	f, err := root.Open(name)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !isPlainKind(info, wantDir) || !os.SameFile(leaf, info) {
		f.Close()
		return nil, nil, errAlbumFileUnsafe
	}
	return f, info, nil
}

// isPlainKind reports whether info is a real directory (if dir) or a regular file, never a symlink
func isPlainKind(info os.FileInfo, dir bool) bool {
	if info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	if dir {
		return info.IsDir()
	}
	return info.Mode().IsRegular()
}

// splitOSRelPath splits an OS specific path relative to a music directory, such as an album's
// left and right path joined. "." is the music directory itself, with no segments
func splitOSRelPath(rel string) ([]string, bool) {
	rel = filepath.Clean(rel)
	if rel == "." {
		return nil, true
	}
	if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return nil, false
	}
	segs := strings.Split(rel, string(filepath.Separator))
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return nil, false
		}
	}
	return segs, true
}

// validateRelPath validates a clean, relative, forward slash album file path no deeper than
// maxAlbumFileDepth, returning its segments. Listing and download both apply it
func validateRelPath(relPath string) ([]string, bool) {
	if relPath == "" || strings.ContainsAny(relPath, "\\\x00") || strings.HasPrefix(relPath, "/") {
		return nil, false
	}
	if path.Clean(relPath) != relPath {
		return nil, false
	}
	segs := strings.Split(relPath, "/")
	if len(segs) > maxAlbumFileDepth+1 {
		return nil, false
	}
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return nil, false
		}
	}
	return segs, true
}

// encodeAlbumFileToken returns an opaque token of the album id and path, signed so that clients can't forge them
func encodeAlbumFileToken(key []byte, albumID int, relPath string) string {
	payload := []byte(strconv.Itoa(albumID) + "/" + relPath)
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(payload))
}

func decodeAlbumFileToken(key []byte, token string) (int, string, bool) {
	data, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(data) <= sha256.Size {
		return 0, "", false
	}
	payload, sig := data[:len(data)-sha256.Size], data[len(data)-sha256.Size:]
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return 0, "", false
	}
	idStr, relPath, ok := strings.Cut(string(payload), "/")
	if !ok {
		return 0, "", false
	}
	albumID, err := strconv.Atoi(idStr)
	if err != nil {
		return 0, "", false
	}
	return albumID, relPath, true
}

func fileStem(name string) string {
	return strings.TrimSuffix(name, filepath.Ext(name))
}

// isSystemName reports whether a file or directory is hidden or OS / NAS metadata
func isSystemName(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch strings.ToLower(name) {
	case "@eadir", "thumbs.db", "ehthumbs.db", "desktop.ini":
		return true
	}
	return false
}

// isAudioExt reports whether the lower case ext is a known audio format, which are served by /stream and /download instead
func isAudioExt(ext string) bool {
	switch ext {
	case ".mp3", ".flac", ".aac", ".m4a", ".m4b", ".m4r", ".ogg", ".oga", ".opus", ".wma",
		".wav", ".wv", ".ape", ".dsf", ".dff", ".aif", ".aiff", ".aifc", ".alac", ".mka",
		".mpc", ".mpp", ".tak", ".tta", ".spx", ".ra", ".mid", ".midi", ".mp1", ".mp2",
		".f4a", ".f4b", ".caf", ".w64", ".rf64", ".3ga", ".oma", ".aa3", ".mod", ".s3m",
		".it", ".669", ".stm":
		return true
	}
	return false
}

// albumFileContentType guesses a content type from the file name only, never the content
func albumFileContentType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".pdf":
		return "application/pdf"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	case ".tif", ".tiff":
		return "image/tiff"
	case ".svg":
		return "image/svg+xml"
	case ".cue", ".log", ".txt", ".nfo", ".md5", ".sfv", ".ffp", ".accurip":
		return "text/plain"
	case ".md":
		return "text/markdown"
	case ".m3u", ".m3u8":
		return "audio/x-mpegurl"
	case ".pls":
		return "audio/x-scpls"
	case ".html", ".htm":
		return "text/html"
	case ".xml":
		return "application/xml"
	case ".json":
		return "application/json"
	case ".rtf":
		return "application/rtf"
	case ".epub":
		return "application/epub+zip"
	}
	if t := mime.TypeByExtension(ext); ext != "" && t != "" {
		return t
	}
	return "application/octet-stream"
}

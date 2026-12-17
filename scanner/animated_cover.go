package scanner

import (
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/djherbis/times"
)

const animatedCoverName = "cover.mp4"

// IsAnimatedCover reserves the same filename for artwork across tag readers and albumFiles.
func IsAnimatedCover(name string) bool {
	return strings.EqualFold(name, animatedCoverName)
}

// The artwork endpoint, like albumFiles, refuses symlinks below the configured
// music root. Don't advertise a video in a folder it can't open.
func (s *Scanner) animatedCoverDirAllowed(musicDir, rel string) bool {
	if !filepath.IsLocal(rel) {
		return false
	}
	for rel != "." {
		dir := filepath.Join(musicDir, rel)
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || s.IsExcluded(dir) {
			return false
		}
		rel = filepath.Dir(rel)
	}
	return true
}

// AnimatedCoverVersion lets the scanner and the streaming handler agree on the
// same file revision without hashing a whole video on each scan or range request.
func AnimatedCoverVersion(info fs.FileInfo) string {
	ts := times.Get(info)
	var changed int64
	if ts.HasChangeTime() {
		changed = ts.ChangeTime().UnixNano()
	}
	return fmt.Sprintf("%x-%x-%x", info.Size(), info.ModTime().UnixNano(), changed)
}

func animatedCoverDimensions(path string, info fs.FileInfo) (int, int) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return 0, 0
	}
	return mp4Dimensions(f, info.Size())
}

// Read just the MP4 track headers, skipping media data even when moov is at
// the end. Bound the number of reads and only descend through moov/trak.
func mp4Dimensions(r io.ReaderAt, size int64) (int, int) {
	remaining := 256
	var find func(start, end int64, path []string) (int, int)
	find = func(start, end int64, path []string) (int, int) {
		var buf [16]byte
		for end-start >= 8 && remaining > 0 {
			remaining--
			if _, err := r.ReadAt(buf[:8], start); err != nil {
				break
			}
			length := int64(binary.BigEndian.Uint32(buf[:4]))
			header := int64(8)
			switch length {
			case 0:
				length = end - start
			case 1:
				header = 16
				if _, err := r.ReadAt(buf[8:], start+8); err != nil {
					return 0, 0
				}
				length = int64(binary.BigEndian.Uint64(buf[8:]))
			}
			if length < header || length > end-start {
				break
			}
			body := start + header
			start += length
			if string(buf[4:8]) != path[0] {
				continue
			}
			if len(path) > 1 {
				if w, h := find(body, start, path[1:]); w > 0 {
					return w, h
				}
				continue
			}
			// Both tkhd versions end in a display matrix followed by 16.16
			// dimensions. Audio tracks have zero dimensions.
			if start-body == 84 || start-body == 96 {
				var display [44]byte
				if _, err := r.ReadAt(display[:], start-44); err != nil {
					continue
				}
				be := binary.BigEndian
				w, h := be.Uint16(display[36:]), be.Uint16(display[40:])
				if w == 0 || h == 0 {
					continue
				}
				// Quarter turns exchange the horizontal and vertical axes.
				if be.Uint32(display[:]) == 0 && be.Uint32(display[16:]) == 0 &&
					be.Uint32(display[4:]) != 0 && be.Uint32(display[12:]) != 0 {
					w, h = h, w
				}
				return int(w), int(h)
			}
		}
		return 0, 0
	}
	return find(0, size, []string{"moov", "trak", "tkhd"})
}

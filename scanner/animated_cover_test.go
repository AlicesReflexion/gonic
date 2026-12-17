package scanner_test

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/mockfs"
)

func TestAnimatedCoverScan(t *testing.T) {
	t.Parallel()
	m := mockfs.New(t)
	m.SetTrack("artist/album/song.flac", func(*mockfs.TagInfo) {})
	m.AddCover("artist/album/cover.jpg")
	scan := func() db.Album {
		t.Helper()
		m.ScanAndClean()
		var a db.Album
		require.NoError(t, m.DB().Where("right_path=?", "album").Preload("Tracks").First(&a).Error)
		require.Equal(t, "cover.jpg", a.Cover)
		require.Len(t, a.Tracks, 1)
		require.Equal(t, "song.flac", a.Tracks[0].Filename)
		return a
	}
	a := scan()
	require.Empty(t, a.AnimatedCover)
	// Simulate a row from a previous scan with an MP4-capable tag reader.
	require.NoError(t, m.DB().Create(&db.Track{AlbumID: a.ID, Filename: "cover.mp4"}).Error)
	path := filepath.Join(m.TmpDir(), "artist", "album", "cover.mp4")
	box := func(name string, body []byte) []byte {
		b := binary.BigEndian.AppendUint32(nil, uint32(len(body)+8))
		return append(append(b, name...), body...)
	}
	track := func(w, h uint16) []byte {
		header := make([]byte, 84)
		// A 90 degree display rotation makes the landscape frame portrait.
		binary.BigEndian.PutUint32(header[44:], 1<<16)
		binary.BigEndian.PutUint32(header[52:], 0xffff0000)
		binary.BigEndian.PutUint16(header[76:], w)
		binary.BigEndian.PutUint16(header[80:], h)
		return box("trak", box("tkhd", header))
	}
	video := append(box("mdat", make([]byte, 64)), box("moov", append(track(0, 0), track(1200, 900)...))...)
	require.NoError(t, os.WriteFile(path, video, 0o600))
	a = scan()
	require.Equal(t, "cover.mp4", a.AnimatedCover)
	require.Equal(t, 900, a.AnimatedCoverWidth)
	require.Equal(t, 1200, a.AnimatedCoverHeight)
	require.NotEmpty(t, a.AnimatedCoverVersion)
	require.Equal(t, a.AnimatedCoverVersion, scan().AnimatedCoverVersion)

	require.NoError(t, os.WriteFile(path, []byte("truncated"), 0o600))
	b := scan()
	require.NotEmpty(t, b.AnimatedCoverVersion)
	require.NotEqual(t, a.AnimatedCoverVersion, b.AnimatedCoverVersion)
	require.Zero(t, b.AnimatedCoverWidth)
	require.Zero(t, b.AnimatedCoverHeight)
	require.NoError(t, os.Remove(path))
	require.Empty(t, scan().AnimatedCoverVersion)
}

func TestAnimatedCoverNameAndExclusion(t *testing.T) {
	t.Parallel()
	m := mockfs.NewWithExcludePattern(t, `excluded[/\\]cover\.mp4$`)
	for _, dir := range []string{"album", "excluded"} {
		m.SetTrack(dir+"/song.flac", func(*mockfs.TagInfo) {})
	}
	m.AddCover("album/Cover.MP4")
	m.AddCover("excluded/cover.mp4")
	m.ScanAndClean()
	var albums []db.Album
	require.NoError(t, m.DB().Where("animated_cover_version <> ''").Find(&albums).Error)
	require.Len(t, albums, 1)
	require.Equal(t, "Cover.MP4", albums[0].AnimatedCover)
}

func TestAnimatedCoverWithoutIndexedTracks(t *testing.T) {
	t.Parallel()
	m := mockfs.New(t)
	m.SetTrack("album/broken.flac", func(info *mockfs.TagInfo) { info.Error = os.ErrInvalid })
	m.AddCover("album/cover.mp4")
	_, err := m.ScanAndCleanErr()
	require.Error(t, err)
	var album db.Album
	require.NoError(t, m.DB().Where("right_path=?", "album").First(&album).Error)
	require.Empty(t, album.AnimatedCoverVersion)
}

func TestAnimatedCoverSymlinks(t *testing.T) {
	t.Parallel()
	m := mockfs.New(t)
	m.SetTrack("album/song.flac", func(*mockfs.TagInfo) {})
	m.AddCover("album/cover.mp4")
	m.SetTrack("other/song.flac", func(*mockfs.TagInfo) {})
	source := filepath.Join(m.TmpDir(), "album", "cover.mp4")
	if err := os.Symlink(source, filepath.Join(m.TmpDir(), "other", "cover.mp4")); err != nil {
		t.Skipf("can't create symlinks here: %v", err)
	}
	m.ScanAndClean()
	var other db.Album
	require.NoError(t, m.DB().Where("right_path=?", "other").First(&other).Error)
	require.Empty(t, other.AnimatedCover)
}

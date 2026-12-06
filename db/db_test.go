package db

import (
	"io"
	"log"
	"math/rand"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/deps"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

func TestGetSetting(t *testing.T) {
	t.Parallel()

	key := SettingKey(randKey())
	value := "howdy"

	testDB, err := NewMock(deps.DBDriverOptions())
	if err != nil {
		t.Fatalf("error creating db: %v", err)
	}

	require.NoError(t, testDB.SetSetting(key, value))

	actual, err := testDB.GetSetting(key)
	require.NoError(t, err)
	require.Equal(t, value, actual)

	require.NoError(t, testDB.SetSetting(key, value))
	actual, err = testDB.GetSetting(key)
	require.NoError(t, err)
	require.Equal(t, value, actual)
}

func TestPreloadManyRows(t *testing.T) {
	t.Parallel()

	testDB, err := NewMock(deps.DBDriverOptions())
	require.NoError(t, err)

	const n = 40_000
	require.NoError(t, testDB.Exec(`
		WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<?)
		INSERT INTO artists (id, name) SELECT i, 'artist '||i FROM c`, n).Error)
	require.NoError(t, testDB.Exec(`INSERT INTO artist_stars (user_id, artist_id, star_date) SELECT 1, id, datetime() FROM artists WHERE id%50=0`).Error)
	require.NoError(t, testDB.Exec(`INSERT INTO artist_infos (id, image_url) SELECT id, 'x' FROM artists WHERE id%3=0`).Error)

	var artists []*Artist
	require.NoError(t, testDB.
		Preload("ArtistStar", "user_id=?", 1).
		Preload("ArtistRating", "user_id=?", 1).
		Preload("Info").
		Order("id").
		Find(&artists).
		Error)

	require.Len(t, artists, n)
	for _, a := range artists {
		require.Equal(t, a.ID%50 == 0, a.ArtistStar != nil, "artist %d star", a.ID)
		require.Nil(t, a.ArtistRating, "artist %d rating", a.ID)
		require.Equal(t, a.ID%3 == 0, a.Info != nil, "artist %d info", a.ID)
	}
}

func TestMigrateAddAlbumInfoLastFMGenres(t *testing.T) {
	t.Parallel()

	testDB, err := NewMock(deps.DBDriverOptions())
	require.NoError(t, err)

	require.NoError(t, testDB.Save(&Album{ID: 1, LeftPath: "a", RightPath: "b", RootDir: "/"}).Error)
	require.NoError(t, testDB.Save(&Album{ID: 2, LeftPath: "a", RightPath: "c", RootDir: "/"}).Error)
	require.NoError(t, testDB.Save(&Album{ID: 3, LeftPath: "a", RightPath: "d", RootDir: "/"}).Error)

	freshAt := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, testDB.Save(&AlbumInfo{
		ID:          1,
		LastFMNotes: "existing notes",
		UpdatedAt:   freshAt,
	}).Error)
	require.NoError(t, testDB.Model(&AlbumInfo{}).Where("id=?", 1).UpdateColumn("updated_at", freshAt).Error)

	require.NoError(t, testDB.Save(&AlbumInfo{
		ID:           2,
		LastFMGenres: "Rock",
		UpdatedAt:    freshAt,
	}).Error)
	require.NoError(t, testDB.Model(&AlbumInfo{}).Where("id=?", 2).UpdateColumn("updated_at", freshAt).Error)

	// Simulate a pre-migration SQLite row whose newly added last_fm_genres column is NULL.
	require.NoError(t, testDB.Save(&AlbumInfo{
		ID:          3,
		LastFMNotes: "null genres notes",
		UpdatedAt:   freshAt,
	}).Error)
	require.NoError(t, testDB.Exec("UPDATE album_infos SET last_fm_genres = NULL, updated_at = ? WHERE id = ?", freshAt, 3).Error)

	require.NoError(t, migrateAddAlbumInfoLastFMGenres(testDB.DB, MigrationContext{}))

	var row1, row2, row3 AlbumInfo
	require.NoError(t, testDB.First(&row1, "id=?", 1).Error)
	require.Equal(t, "existing notes", row1.LastFMNotes)
	require.True(t, row1.UpdatedAt.IsZero())

	require.NoError(t, testDB.First(&row2, "id=?", 2).Error)
	require.Equal(t, "Rock", row2.LastFMGenres)
	require.Equal(t, freshAt, row2.UpdatedAt.UTC().Truncate(time.Second))

	require.NoError(t, testDB.First(&row3, "id=?", 3).Error)
	require.Equal(t, "null genres notes", row3.LastFMNotes)
	require.True(t, row3.UpdatedAt.IsZero())
}

func randKey() string {
	letters := []rune("abcdef0123456789")
	b := make([]rune, 16)
	for i := range b {
		b[i] = letters[rand.Intn(len(letters))]
	}
	return string(b)
}

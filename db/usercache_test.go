package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/deps"
)

func TestUserCache(t *testing.T) {
	t.Parallel()

	testDB, err := NewMock(deps.DBDriverOptions())
	require.NoError(t, err)

	cache := NewUserCache(testDB, time.Hour)

	user, err := cache.GetUserByName("admin")
	require.NoError(t, err)
	require.NotNil(t, user)
	require.Equal(t, "admin", user.Password)

	// callers get copies, so they can't change the cached user
	user.Password = "changed by caller"
	user, err = cache.GetUserByName("admin")
	require.NoError(t, err)
	require.Equal(t, "admin", user.Password)

	// writes are seen once the cache is invalidated
	require.NoError(t, testDB.Model(&User{}).Where("name=?", "admin").Update("password", "new").Error)
	user, err = cache.GetUserByName("admin")
	require.NoError(t, err)
	require.Equal(t, "admin", user.Password)
	cache.Invalidate()
	user, err = cache.GetUserByName("admin")
	require.NoError(t, err)
	require.Equal(t, "new", user.Password)

	// misses aren't cached, so new users can log in straight away
	user, err = cache.GetUserByName("later")
	require.NoError(t, err)
	require.Nil(t, user)
	require.NoError(t, testDB.Create(&User{Name: "later", Password: "pw"}).Error)
	user, err = cache.GetUserByName("later")
	require.NoError(t, err)
	require.NotNil(t, user)

	var nilCache *UserCache
	nilCache.Invalidate()
}

func TestUserCacheExpires(t *testing.T) {
	t.Parallel()

	testDB, err := NewMock(deps.DBDriverOptions())
	require.NoError(t, err)

	cache := NewUserCache(testDB, time.Nanosecond)
	_, err = cache.GetUserByName("admin")
	require.NoError(t, err)

	require.NoError(t, testDB.Model(&User{}).Where("name=?", "admin").Update("password", "new").Error)
	time.Sleep(time.Millisecond)
	user, err := cache.GetUserByName("admin")
	require.NoError(t, err)
	require.Equal(t, "new", user.Password)
}

func TestListSortIndexes(t *testing.T) {
	t.Parallel()

	testDB, err := NewMock(deps.DBDriverOptions())
	require.NoError(t, err)

	for _, name := range []string{
		"idx_albums_tag_title",
		"idx_albums_tag_year",
		"idx_artists_name_nocase",
		"idx_tracks_tag_title",
	} {
		var count int
		require.NoError(t, testDB.Raw(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?`, name).Row().Scan(&count))
		require.Equal(t, 1, count, name)
	}
}

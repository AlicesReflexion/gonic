package db

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/deps"
)

func TestGetRYMList(t *testing.T) {
	t.Parallel()

	testDB, err := NewMock(deps.DBDriverOptions())
	require.NoError(t, err)

	genres, err := testDB.GetRYMList(RYMGenres)
	require.NoError(t, err)
	require.Len(t, genres, 2922)
	require.Equal(t, &RYMEntry{ID: 5, Name: "Rock", Parents: []int{}}, genres[0])
	require.Contains(t, genres, &RYMEntry{ID: 380, Name: "J-Pop", Parents: []int{36, 60756}})

	descriptors, err := testDB.GetRYMList(RYMDescriptors)
	require.NoError(t, err)
	require.Len(t, descriptors, 516)
}

func TestSetAlbumDescriptors(t *testing.T) {
	t.Parallel()

	testDB, err := NewMock(deps.DBDriverOptions())
	require.NoError(t, err)
	album := Album{RootDir: "/", RightPath: "a"}
	require.NoError(t, testDB.Create(&album).Error)
	list, err := testDB.GetRYMList(RYMDescriptors)
	require.NoError(t, err)

	for _, want := range [][]int{{list[0].ID, list[1].ID}, {list[1].ID, list[2].ID}, nil} {
		require.NoError(t, testDB.SetAlbumDescriptors(album.ID, want))
		var got []int
		require.NoError(t, testDB.Table("album_descriptors").Where("album_id=?", album.ID).Order("descriptor_id").Pluck("descriptor_id", &got).Error)
		require.Equal(t, want, got)
	}
	require.Error(t, testDB.SetAlbumDescriptors(album.ID, []int{-1}))
}

func TestParseRYMList(t *testing.T) {
	t.Parallel()

	entries, err := parseRYMList("1\tA\t\r\n2\tB\t1\r\n3\tC, D\t1,2\r\n")
	require.NoError(t, err)
	require.Equal(t, []*RYMEntry{
		{ID: 1, Name: "A", Parents: []int{}},
		{ID: 2, Name: "B", Parents: []int{1}},
		{ID: 3, Name: "C, D", Parents: []int{1, 2}},
	}, entries)
}

func TestGenreTree(t *testing.T) {
	t.Parallel()

	testDB, err := NewMock(deps.DBDriverOptions())
	require.NoError(t, err)
	tree, err := testDB.GetGenreTree()
	require.NoError(t, err)

	for names, want := range map[string][]string{
		"European Free Jazz":           {"Free Jazz", "Avant-Garde Jazz", "Jazz"},
		"European Free Jazz;Free Jazz": {"Avant-Garde Jazz", "Jazz"},
		"Shoegaze;Jazz":                {"Alternative Rock", "Rock"},
		"Rock":                         nil,
		"not on the list":              nil,
	} {
		require.Equal(t, want, tree.Ancestors(strings.Split(names, ";")), names)
	}
	require.Equal(t, "Post-Rock", tree.Name("post-rock"))
	require.Equal(t, "not on the list", tree.Name("not on the list"))

	// several parents, which have an ancestor in common
	ancestors := tree.Ancestors([]string{"Crossover Thrash"})
	require.Subset(t, ancestors, []string{"Thrash Metal", "Hardcore Punk", "Metal", "Punk Rock", "Rock"})
	seen := map[string]struct{}{}
	for _, name := range ancestors {
		require.NotContains(t, seen, name)
		seen[name] = struct{}{}
	}
}

func TestMigrateGenreTree(t *testing.T) {
	t.Parallel()

	testDB, err := NewMock(deps.DBDriverOptions())
	require.NoError(t, err)
	for _, stmt := range []string{
		`DROP TABLE rym_genres_parents`,
		`DROP TABLE rym_genres`,
		`INSERT INTO albums (id, right_path) VALUES (1, 'a'), (2, 'b'), (3, 'c'), (4, 'd')`,
		`INSERT INTO tracks (id, album_id, filename) VALUES (1, 1, 'a')`,
		`INSERT INTO genres (id, name) VALUES (1, 'Free Jazz'), (2, 'Jazz'), (3, 'Polka, Rock'), (4, 'free jazz'), (5, 'post-rock')`,
		`INSERT INTO album_genres (album_id, genre_id) VALUES (1, 1), (1, 2), (2, 3), (3, 1), (3, 4), (4, 5)`,
		`INSERT INTO track_genres (track_id, genre_id) VALUES (1, 4)`,
	} {
		require.NoError(t, testDB.Exec(stmt).Error)
	}
	require.NoError(t, migrateGenreTree(testDB.DB, MigrationContext{}))

	genres := func(query string) string {
		var ret string
		require.NoError(t, testDB.Raw(`SELECT group_concat(name||iif(inherited, '*', ''), ';' ORDER BY inherited, name)
			FROM genres JOIN `+query).Row().Scan(&ret))
		return ret
	}
	require.Equal(t, "Free Jazz;Jazz;Avant-Garde Jazz*", genres(`album_genres ON genre_id=id WHERE album_id=1`))
	require.Equal(t, "Polka, Rock", genres(`album_genres ON genre_id=id WHERE album_id=2`))
	require.Equal(t, "Free Jazz;Avant-Garde Jazz*;Jazz*", genres(`album_genres ON genre_id=id WHERE album_id=3`))
	require.Equal(t, "Post-Rock;Rock*", genres(`album_genres ON genre_id=id WHERE album_id=4`))
	require.Equal(t, "Free Jazz;Avant-Garde Jazz*;Jazz*", genres(`track_genres ON genre_id=id WHERE track_id=1`))
}

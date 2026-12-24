package library

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/scrobble"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
)

type service struct{}

func (service) Name() string                     { return "service" }
func (service) IsUserAuthenticated(db.User) bool { return true }
func (service) Scrobble(context.Context, db.User, scrobble.Track, time.Time, bool) error {
	return nil
}

func newActionFixture(t *testing.T) (*fixture, *client, *db.User) {
	t.Helper()
	f := newFixture(t)
	f.scrobbles = scrobble.NewQueue(f.DB(), []scrobble.Scrobbler{service{}})
	return f, f.newClient(1), &db.User{ID: 1}
}

func TestDoStarAndRate(t *testing.T) {
	t.Parallel()
	f, c, user := newActionFixture(t)
	album, track := f.track(0, 0, 0)
	artist := f.id(`SELECT id FROM artists LIMIT 1`)
	stamp := time.UnixMilli(1600000000123)

	for table, item := range map[string]specid.ID{
		"userAlbums":  {Type: specid.Album, Value: album},
		"userArtists": {Type: specid.Artist, Value: artist},
		"userSongs":   {Type: specid.Track, Value: track},
	} {
		var n int
		do := func(action Action) map[string]any {
			t.Helper()
			n++
			action.Item = item
			require.NoError(t, f.Do(t.Context(), user, fmt.Sprint(item, n), action))
			c.requireUpToDate()
			return c.tables[table][item.String()]
		}
		require.InDelta(t, stamp.UnixMilli(), do(Action{Type: ActionStar, Time: stamp})["starred"], 0)
		require.InDelta(t, time.Now().UnixMilli(), do(Action{Type: ActionStar})["starred"], 10_000)
		require.InDelta(t, time.Now().UnixMilli(), do(Action{Type: ActionStar, Time: time.Now().Add(time.Hour)})["starred"], 10_000)
		require.InDelta(t, 3, do(Action{Type: ActionRate, Rating: 3})["rating"], 0)
		require.InDelta(t, 5, do(Action{Type: ActionRate, Rating: 5})["rating"], 0)
		require.Nil(t, do(Action{Type: ActionUnstar})["starred"])
		require.Nil(t, do(Action{Type: ActionRate}))
		require.Nil(t, do(Action{Type: ActionUnstar}))
	}
}

func TestDoPlay(t *testing.T) {
	t.Parallel()
	f, c, user := newActionFixture(t)
	album, track := f.track(0, 0, 0)
	item := specid.ID{Type: specid.Track, Value: track}
	f.exec(`UPDATE tracks SET length=100, tag_brainz_id='recording' WHERE id=?`, track)
	f.exec(`UPDATE albums SET tag_brainz_id='release' WHERE id=?`, album)

	played := func(count, duration int, stamp time.Time) {
		t.Helper()
		c.requireUpToDate()
		row := c.tables["userSongs"][item.String()]
		require.InDelta(t, count, row["playCount"], 0)
		require.InDelta(t, duration, row["playDuration"], 0)
		require.InDelta(t, stamp.UnixMilli(), row["played"], 0)
	}
	// different zones, as their text would sort differently
	first := time.UnixMilli(1600000000123).In(time.FixedZone("", 5*3600))
	second := first.Add(time.Hour).In(time.FixedZone("", -5*3600))

	require.NoError(t, f.Do(t.Context(), user, "1", Action{Type: ActionPlay, Item: item, Time: first}))
	played(1, 100, first)
	require.NoError(t, f.Do(t.Context(), user, "1", Action{Type: ActionPlay, Item: item, Time: first}))
	played(1, 100, first)
	require.NoError(t, f.Do(t.Context(), user, "2", Action{Type: ActionPlay, Item: item, Time: second}))
	played(2, 200, second)
	require.NoError(t, f.Do(t.Context(), user, "3", Action{Type: ActionPlay, Item: item, Time: first}))
	played(3, 300, second)
	now := time.Now().Truncate(time.Millisecond)
	require.NoError(t, f.Do(t.Context(), user, "4", Action{Type: ActionNowPlaying, Item: item, Time: now}))
	played(3, 300, now)

	// a tag can say anything
	f.exec(`UPDATE tracks SET tag_track_number=-1 WHERE id=?`, track)
	require.NoError(t, f.Do(t.Context(), user, "5", Action{Type: ActionNowPlaying, Item: item, Time: now}))
	f.exec(`UPDATE tracks SET tag_track_number=1 WHERE id=?`, track)

	// another user's messages are their own
	f.exec(`INSERT INTO users (id, name, password) VALUES (2, 'other', 'other')`)
	require.NoError(t, f.Do(t.Context(), &db.User{ID: 2}, "1", Action{Type: ActionPlay, Item: item, Time: first}))

	require.Equal(t, 5, f.id(`SELECT count(*) FROM scrobble_queue`))
	require.Equal(t, 1, f.id(`SELECT count(*) FROM scrobble_queue WHERE NOT submission AND time=?`, now.UnixMilli()))
	var encoded string
	require.NoError(t, f.DB().DB.DB().QueryRow(`SELECT track FROM scrobble_queue WHERE user_id=2`).Scan(&encoded))
	require.JSONEq(t, `{"Track": "title-0", "Artist": "artist-0", "Album": "album-0", "AlbumArtist": "artist-0", "TrackNumber": 1,
		"Duration": 100000000000, "MusicBrainzID": "recording", "MusicBrainzReleaseID": "release"}`, encoded)
}

func TestDoErrors(t *testing.T) {
	t.Parallel()
	f, _, user := newActionFixture(t)
	album, track := f.track(0, 0, 0)
	trackID, albumID := specid.ID{Type: specid.Track, Value: track}, specid.ID{Type: specid.Album, Value: album}

	for _, action := range []Action{
		{Type: "other", Item: trackID},
		{Type: ActionStar},
		{Type: ActionStar, Item: specid.ID{Type: specid.Podcast, Value: 1}},
		{Type: ActionRate, Item: trackID, Rating: 6},
		{Type: ActionRate, Item: trackID, Rating: -1},
		{Type: ActionPlay, Item: trackID},
		{Type: ActionPlay, Item: albumID, Time: time.Now()},
	} {
		require.ErrorIs(t, f.Do(t.Context(), user, "1", action), ErrInvalid)
	}
	// it would look like a repeated one the next time
	require.ErrorIs(t, f.Do(t.Context(), user, "", Action{Type: ActionStar, Item: trackID}), ErrInvalid)
	for _, action := range []string{ActionStar, ActionUnstar, ActionRate, ActionPlay, ActionNowPlaying} {
		err := f.Do(t.Context(), user, "1", Action{Type: action, Item: specid.ID{Type: specid.Track, Value: 9999}, Time: time.Now()})
		require.ErrorIs(t, err, ErrNotFound)
	}
	// failed ones don't count as done
	require.Zero(t, f.id(`SELECT count(*) FROM library_messages`))
	require.NoError(t, f.Do(t.Context(), user, "1", Action{Type: ActionStar, Item: trackID}))
	require.Equal(t, 1, f.id(`SELECT count(*) FROM track_stars`))

	f.restart()
	require.Equal(t, 1, f.id(`SELECT count(*) FROM library_messages`))
	f.exec(`UPDATE library_messages SET created=?`, time.Now().Add(-messageMaxAge-time.Hour).UnixMilli())
	f.restart()
	require.Zero(t, f.id(`SELECT count(*) FROM library_messages`))
}

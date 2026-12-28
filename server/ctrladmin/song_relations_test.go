package ctrladmin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/lastfm"
	"go.senan.xyz/gonic/relations"
	"go.senan.xyz/gonic/server/ctrladmin/adminui"
)

// asker is MusicBrainz that knows all songs, and a Genius that had enough for the day
type asker struct{}

func (asker) TrackGetRelations(_ context.Context, source, _, _, _, _ string) (lastfm.Relations, error) {
	if source == relations.MusicBrainz {
		return lastfm.Relations{Sources: []lastfm.RelationSource{{Name: source, Status: "ok"}}}, nil
	}
	return lastfm.Relations{Sources: []lastfm.RelationSource{{Name: source, Status: "failed", RetryAfter: 5*3600 + 60}}}, nil
}

func TestSongRelations(t *testing.T) {
	t.Parallel()

	controller := newAlbumFilesTestController(t)
	dbc := controller.dbc
	controller.songRelations = relations.New(dbc, asker{}, func() bool { return false })
	album := db.Album{RightPath: "album"}
	require.NoError(t, dbc.Create(&album).Error)
	for i := range 5 {
		require.NoError(t, dbc.Create(&db.Track{AlbumID: album.ID, Filename: fmt.Sprint(i), TagTitle: "title", TagTrackArtist: "artist"}).Error)
	}

	render := respHandler(adminui.TemplatesFS, func(path string) string { return path })
	page := func(handler handlerAdmin, isAdmin bool) string {
		req := httptest.NewRequest(http.MethodGet, "/admin/home", nil)
		req = req.WithContext(context.WithValue(req.Context(), CtxUser, &db.User{Name: "user", IsAdmin: isAdmin}))
		rec := httptest.NewRecorder()
		render(handler).ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		return strings.Join(strings.Fields(rec.Body.String()), " ")
	}

	// the button needs the api key, and goes once it was used
	const button = `value="add song relations"`
	require.NotContains(t, page(controller.ServeHome, true), button)
	require.NoError(t, dbc.SetSetting(db.LastFMAPIKey, "key"))
	require.Contains(t, page(controller.ServeHome, true), button)
	require.NotContains(t, page(controller.ServeHome, false), "song relations")

	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = controller.songRelations.Run(ctx)
	}()
	defer func() { cancel(); <-stopped }()
	require.Empty(t, controller.ServeStartSongRelationsDo(nil).flashW)
	require.NotContains(t, page(controller.ServeHome, true), button)
	require.Eventually(t, func() bool {
		progress, err := controller.songRelations.Progress(t.Context())
		return err == nil && progress.Sources[0].Done == 5 && !progress.Sources[1].PausedUntil.IsZero()
	}, 10*time.Second, 10*time.Millisecond)

	progress := page(controller.ServeSongRelations, true)
	require.Contains(t, page(controller.ServeHome, true), progress)
	require.Contains(t, progress, "0 relations between songs in the library")
	require.Contains(t, progress, `5 of 5 songs</span> <progress class="w-full" value="5" max="5"></progress> </label> <p class="text-green-500">done</p>`)
	require.Contains(t, progress, "0 of 5 songs")
	require.Contains(t, progress, "enough requests for now, goes on 5 hours from now")
	require.Contains(t, progress, " failed, they are tried again later")
}

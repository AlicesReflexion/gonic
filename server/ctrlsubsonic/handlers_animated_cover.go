package ctrlsubsonic

import (
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/jinzhu/gorm"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/scanner"
	"go.senan.xyz/gonic/server/ctrlsubsonic/params"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
)

func (c *Controller) ServeGetAnimatedCoverArt(w http.ResponseWriter, r *http.Request) *spec.Response {
	params := r.Context().Value(CtxParams).(params.Params)
	rawID, err := params.Get("id")
	if err != nil || rawID == "" {
		return spec.NewError(10, "please provide an `id` parameter")
	}
	notFound := func() *spec.Response { return spec.NewError(70, "animated cover not found") }
	albumID, version, ok := strings.Cut(rawID, "-anim-")
	id, err := specid.New(albumID)
	if !ok || version == "" || err != nil || id.Type != specid.Album || id.Value <= 0 {
		return notFound()
	}

	var album db.Album
	err = c.dbc.Where("EXISTS (SELECT 1 FROM tracks WHERE album_id=albums.id)").First(&album, id.Value).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return notFound()
	}
	if err != nil {
		log.Printf("error loading animated cover for album %d: %v", id.Value, err)
		return spec.NewError(0, "error loading album")
	}
	if rawID != spec.AnimatedCoverID(&album) || !scanner.IsAnimatedCover(album.AnimatedCover) {
		return notFound()
	}
	dir, err := c.albumDir(&album)
	if err != nil || c.scanner.IsExcluded(dir.absPath(album.AnimatedCover)) {
		return notFound()
	}
	root, err := dir.openAlbumRoot()
	if err != nil {
		return notFound()
	}
	file, info, err := openNoFollow(root, []string{album.AnimatedCover}, false)
	root.Close() // the file can outlive its directory for the duration of the stream
	if err != nil {
		return notFound()
	}
	defer file.Close()
	// Never serve a replacement under an ID cached by clients before the next scan.
	if scanner.AnimatedCoverVersion(info) != version {
		return notFound()
	}

	w.Header().Set("Content-Type", spec.AnimatedCoverType)
	w.Header().Set("Cache-Control", "private, max-age=1209600, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("ETag", strconv.Quote(rawID))
	http.ServeContent(w, r, album.AnimatedCover, info.ModTime(), file)
	return nil
}

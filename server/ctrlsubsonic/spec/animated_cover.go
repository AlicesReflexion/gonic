package spec

import (
	"fmt"

	"go.senan.xyz/gonic/db"
)

// https://github.com/opensubsonic/opensubsonic.github.io/discussions/273
type AnimatedCoverArt struct {
	ID          string `xml:"id,attr"               json:"id"`
	AspectRatio string `xml:"aspectRatio,attr"      json:"aspectRatio"`
	ContentType string `xml:"contentType,attr"      json:"contentType"`
	Width       int    `xml:"width,attr,omitempty"  json:"width,omitempty"`
	Height      int    `xml:"height,attr,omitempty" json:"height,omitempty"`
}

const AnimatedCoverType = "video/mp4"

func AnimatedCoverID(a *db.Album) string {
	return a.SID().String() + "-anim-" + a.AnimatedCoverVersion
}

func animatedCoverArt(a *db.Album) []AnimatedCoverArt {
	if a.AnimatedCoverVersion == "" {
		return nil
	}
	w, h := a.AnimatedCoverWidth, a.AnimatedCoverHeight
	ratio := "1:1" // assume square artwork if the display size is unknown
	if w > 0 && h > 0 {
		x, y := w, h
		for y != 0 {
			x, y = y, x%y
		}
		ratio = fmt.Sprintf("%d:%d", w/x, h/x)
	}
	return []AnimatedCoverArt{{
		ID:          AnimatedCoverID(a),
		AspectRatio: ratio,
		ContentType: AnimatedCoverType,
		Width:       w,
		Height:      h,
	}}
}

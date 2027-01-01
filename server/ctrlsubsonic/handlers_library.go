package ctrlsubsonic

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/library"
	"go.senan.xyz/gonic/server/ctrlsubsonic/params"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
)

// ServeGetLibrary sends the whole library, for clients that keep a copy of it. see package library
func (c *Controller) ServeGetLibrary(w http.ResponseWriter, r *http.Request) *spec.Response {
	user := r.Context().Value(CtxUser).(*db.User)
	file, err := c.library.File(r.Context(), user.ID)
	if err != nil {
		return spec.NewError(0, "get library: %v", err)
	}

	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Cache-Control", "no-store")
	header.Set("Vary", "Accept-Encoding")
	if acceptsGzip(r) {
		header.Set("Content-Encoding", "gzip")
		header.Set("Content-Length", strconv.Itoa(len(file)))
		_, err = w.Write(file)
	} else {
		var gz *gzip.Reader
		if gz, err = gzip.NewReader(bytes.NewReader(file)); err == nil {
			_, err = io.Copy(w, gz)
		}
	}
	if err != nil {
		log.Printf("error writing library: %v", err)
	}
	return nil
}

// ServeGetLibraryChanges sends what changed since a revision
func (c *Controller) ServeGetLibraryChanges(w http.ResponseWriter, r *http.Request) *spec.Response {
	user := r.Context().Value(CtxUser).(*db.User)
	params := r.Context().Value(CtxParams).(params.Params)
	since, err := params.Get("since")
	if err != nil {
		return spec.NewError(10, "please provide a `since` parameter")
	}

	if err := c.library.Sync(r.Context()); err != nil {
		return spec.NewError(0, "sync library: %v", err)
	}
	var data []byte
	switch changes, err := c.library.Changes(r.Context(), user.ID, since); {
	case errors.Is(err, library.ErrReset):
		data = []byte(`{"type":"reset"}`)
	case err != nil:
		return spec.NewError(0, "get library changes: %v", err)
	default:
		data = changes.Data
	}
	writeLibraryJSON(w, r, data)
	return nil
}

// ServeGetPieceMovements sends the parts of a piece
func (c *Controller) ServeGetPieceMovements(w http.ResponseWriter, r *http.Request) *spec.Response {
	return servePiece(w, r, c.library.Movements)
}

// like those of albums and artists
const keepPieceDescription = 30 * 24 * time.Hour

// ServeGetPieceDescription sends the introduction of an article on a piece. it is looked up the first time someone
// wants it, and again once it is old. the old one is good enough if that fails
func (c *Controller) ServeGetPieceDescription(w http.ResponseWriter, r *http.Request) *spec.Response {
	return servePiece(w, r, func(ctx context.Context, id string) ([]byte, error) {
		stored, err := c.library.Description(ctx, id)
		if err != nil {
			return nil, err
		}
		if stored.Answer != nil && time.Since(stored.Updated) < keepPieceDescription {
			return stored.Answer, nil
		}
		answer, err := c.lookUpPieceDescription(ctx, id, stored.MBID)
		if stored.Answer != nil && (err != nil || answer.Status != "ok") {
			return stored.Answer, nil
		}
		if err != nil {
			return nil, err
		}
		return json.Marshal(answer)
	})
}

type pieceDescription struct {
	Status     string `json:"status"`
	RetryAfter int    `json:"retryAfter,omitempty"`
	Text       string `json:"text,omitempty"`
	Title      string `json:"title,omitempty"`
	URL        string `json:"url,omitempty"`
	Source     string `json:"source,omitempty"`
	License    string `json:"license,omitempty"`
	About      string `json:"about,omitempty"`
}

// lookUpPieceDescription goes on if the user doesn't wait for it, so that it is there the next time. if they come
// back before that, they get the same one
func (c *Controller) lookUpPieceDescription(ctx context.Context, id, mbid string) (*pieceDescription, error) {
	lookup := c.pieceLookup.DoChan(id, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		return c.askPieceDescription(ctx, id, mbid)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-lookup:
		answer, _ := res.Val.(*pieceDescription)
		return answer, res.Err
	}
}

func (c *Controller) askPieceDescription(ctx context.Context, id, mbid string) (*pieceDescription, error) {
	d, err := c.lastFMClient.WorkGetDescription(ctx, mbid)
	if err != nil {
		return nil, err
	}
	answer := &pieceDescription{cmp.Or(d.Status, "ok"), d.RetryAfter, d.Text, d.Title, d.URL, d.Source, d.License, d.Work.Name}
	if answer.Status != "ok" {
		return answer, nil
	}
	data, err := json.Marshal(answer)
	if err != nil {
		return nil, fmt.Errorf("encode description: %w", err)
	}
	if err := c.library.StoreDescription(ctx, id, data); err != nil {
		log.Printf("error storing description of %s: %v", id, err)
	}
	return answer, nil
}

// ServeGetPieceIncipits sends the opening bars of a piece and its movements
func (c *Controller) ServeGetPieceIncipits(w http.ResponseWriter, r *http.Request) *spec.Response {
	return servePiece(w, r, c.library.Incipits)
}

func servePiece(w http.ResponseWriter, r *http.Request, get func(ctx context.Context, id string) ([]byte, error)) *spec.Response {
	id, err := r.Context().Value(CtxParams).(params.Params).Get("id")
	if err != nil {
		return spec.NewError(10, "please provide an `id` parameter")
	}
	data, err := get(r.Context(), id)
	if errors.Is(err, library.ErrNotFound) {
		return spec.NewError(70, "%s: not found", id)
	}
	if err != nil {
		return spec.NewError(0, "%s: %v", id, err)
	}
	writeLibraryJSON(w, r, data)
	return nil
}

func writeLibraryJSON(w http.ResponseWriter, r *http.Request, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := writeBody(w, r, data); err != nil {
		log.Printf("error writing library: %v", err)
	}
}

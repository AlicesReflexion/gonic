package ctrlsubsonic

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"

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

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := writeBody(w, r, data); err != nil {
		log.Printf("error writing library changes: %v", err)
	}
	return nil
}

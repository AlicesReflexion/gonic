package ctrladmin

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
)

type genresData struct {
	Artist, Album string // what the search fields show
	Matches       []*descriptionMatch
	Selected      *descriptionMatch
	Tagged        []string
	Pickers       []*rymPicker
}

type rymPicker struct {
	Field, Title string
	List, Picked []*db.RYMEntry
}

func (c *Controller) ServeEditGenres(r *http.Request) *Response {
	query := r.URL.Query()
	data := &templateData{}
	genres := &data.Genres
	genres.Artist = strings.TrimSpace(query.Get("artist"))
	genres.Album = strings.TrimSpace(query.Get("album"))
	resp := &Response{template: "edit_genres.tmpl", data: data}

	idStr := query.Get("id")
	if idStr == "" && (genres.Artist == "" || genres.Album == "") {
		resp.flashW = []string{"please enter an artist and an album"}
		return resp
	}
	matches, notFound, err := c.findDescriptions(idStr, genres.Artist, genres.Album)
	if err != nil {
		return &Response{code: http.StatusInternalServerError, err: fmt.Sprintf("error finding matches: %v", err)}
	}
	switch {
	case len(matches) == 0:
		resp.flashW = []string{notFound}
		return resp
	case len(matches) > 1:
		genres.Matches = matches
		return resp
	case matches[0].ID.Type != specid.Album:
		return &Response{code: http.StatusBadRequest, err: "please provide the id of an album"}
	}

	genres.Selected = matches[0]
	genres.Artist, genres.Album = genres.Selected.artist, genres.Selected.album
	albumID := genres.Selected.ID.Value
	if err := c.dbc.Table("genres").Joins("JOIN album_genres ON genre_id=genres.id").
		Where("album_id=? AND NOT inherited AND NOT manual", albumID).
		Order("genres.id").Pluck("name", &genres.Tagged).Error; err != nil {
		return &Response{code: http.StatusInternalServerError, err: fmt.Sprintf("error getting genres of the files: %v", err)}
	}
	genrePicker, err := c.newRYMPicker(db.RYMGenres, "genre", "genres", func(ids *[]int) error {
		return c.dbc.Table("rym_genres").
			Joins("JOIN genres ON genres.name=rym_genres.name").
			Joins("JOIN album_genres ON genre_id=genres.id").
			Where("album_id=? AND manual", albumID).Pluck("rym_genres.id", ids).Error
	})
	if err != nil {
		return &Response{code: http.StatusInternalServerError, err: fmt.Sprintf("error getting genres: %v", err)}
	}
	descriptorPicker, err := c.newRYMPicker(db.RYMDescriptors, "descriptor", "descriptors", func(ids *[]int) error {
		return c.dbc.Table("album_descriptors").Where("album_id=?", albumID).Pluck("descriptor_id", ids).Error
	})
	if err != nil {
		return &Response{code: http.StatusInternalServerError, err: fmt.Sprintf("error getting descriptors: %v", err)}
	}
	genres.Pickers = []*rymPicker{genrePicker, descriptorPicker}
	return resp
}

func (c *Controller) newRYMPicker(name db.RYMList, field, title string, pickedIDs func(*[]int) error) (*rymPicker, error) {
	list, err := c.dbc.GetRYMList(name)
	if err != nil {
		return nil, fmt.Errorf("get list: %w", err)
	}
	var ids []int
	if err := pickedIDs(&ids); err != nil {
		return nil, fmt.Errorf("find picked ones: %w", err)
	}
	picker := &rymPicker{Field: field, Title: title, List: list}
	for _, entry := range list {
		if slices.Contains(ids, entry.ID) {
			picker.Picked = append(picker.Picked, entry)
		}
	}
	return picker, nil
}

func (c *Controller) ServeEditGenresDo(r *http.Request) *Response {
	if err := r.ParseForm(); err != nil {
		return &Response{code: http.StatusBadRequest, err: "couldn't read the form"}
	}
	id, err := specid.New(r.URL.Query().Get("id"))
	if err != nil || id.Type != specid.Album {
		return &Response{code: http.StatusBadRequest, err: "please provide the id of an album"}
	}
	genreIDs, err := parseRYMIDs(r.PostForm["genre"])
	if err != nil {
		return &Response{code: http.StatusBadRequest, err: "please provide valid genres"}
	}
	descriptorIDs, err := parseRYMIDs(r.PostForm["descriptor"])
	if err != nil {
		return &Response{code: http.StatusBadRequest, err: "please provide valid descriptors"}
	}

	resp := &Response{redirect: fmt.Sprintf("/admin/edit_genres?id=%s", id)}
	if err := c.dbc.Transaction(func(tx *db.DB) error {
		if err := c.scanner.SetManualGenres(tx, id.Value, genreIDs); err != nil {
			return fmt.Errorf("set genres: %w", err)
		}
		if err := tx.SetAlbumDescriptors(id.Value, descriptorIDs); err != nil {
			return fmt.Errorf("set descriptors: %w", err)
		}
		return nil
	}); err != nil {
		resp.flashW = []string{fmt.Sprintf("couldn't save: %v", err)}
		return resp
	}
	resp.flashN = []string{"genres and descriptors saved"}
	return resp
}

// parseRYMIDs returns every id once
func parseRYMIDs(values []string) ([]int, error) {
	ids := make([]int, 0, len(values))
	for _, value := range values {
		id, err := strconv.Atoi(value)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

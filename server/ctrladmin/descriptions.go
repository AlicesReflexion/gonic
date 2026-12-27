package ctrladmin

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/jinzhu/gorm"
	"github.com/rainycape/unidecode"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/infocache/albuminfocache"
	"go.senan.xyz/gonic/infocache/artistinfocache"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
)

type descriptionData struct {
	Artist, Album string // what the search fields show
	Matches       []*descriptionMatch
	Selected      *descriptionMatch
	Text          string
	Manual        bool
}

type descriptionMatch struct {
	ID            specid.ID
	Name, Detail  string
	artist, album string
	credits       []string // albums by several artists can be found by the whole credit, or by any one of them
}

func (c *Controller) ServeEditDescription(r *http.Request) *Response {
	query := r.URL.Query()
	data := &templateData{}
	desc := &data.Description
	desc.Artist = strings.TrimSpace(query.Get("artist"))
	desc.Album = strings.TrimSpace(query.Get("album"))
	resp := &Response{template: "edit_description.tmpl", data: data}

	matches, notFound, err := c.findDescriptions(query.Get("id"), desc.Artist, desc.Album)
	if err != nil {
		return &Response{code: http.StatusInternalServerError, err: fmt.Sprintf("error finding matches: %v", err)}
	}
	switch len(matches) {
	case 0:
		resp.flashW = []string{notFound}
		return resp
	case 1:
	default:
		desc.Matches = matches
		return resp
	}

	desc.Selected = matches[0]
	desc.Artist, desc.Album = desc.Selected.artist, desc.Selected.album
	desc.Text, desc.Manual, err = c.currentDescription(desc.Selected.ID)
	if err != nil {
		return &Response{code: http.StatusInternalServerError, err: fmt.Sprintf("error getting description: %v", err)}
	}
	return resp
}

// findDescriptions finds artists and albums by id if there is one, or by name. it also returns
// what to tell the admin if there are none.
func (c *Controller) findDescriptions(idStr, artist, album string) ([]*descriptionMatch, string, error) {
	switch {
	case idStr != "":
		const notFound = "that artist or album doesn't exist (anymore)"
		id, err := specid.New(idStr)
		if err != nil {
			return nil, notFound, nil //nolint:nilerr // not an id we gave out
		}
		matches, err := c.descriptionMatchesByID(id)
		return matches, notFound, err
	case artist == "":
		return nil, "please enter an artist", nil
	case album == "":
		matches, err := c.artistMatches(artist)
		return matches, fmt.Sprintf("couldn't find the artist %q", artist), err
	default:
		matches, err := c.albumMatches(artist, album)
		return matches, fmt.Sprintf("couldn't find the album %q by %q", album, artist), err
	}
}

func (c *Controller) ServeEditDescriptionDo(r *http.Request) *Response {
	if err := r.ParseForm(); err != nil {
		return &Response{code: http.StatusBadRequest, err: "couldn't read the form"}
	}
	id, err := specid.New(r.URL.Query().Get("id"))
	if err != nil {
		return &Response{code: http.StatusBadRequest, err: "please provide a valid id"}
	}
	text := strings.TrimSpace(strings.ReplaceAll(r.PostForm.Get("text"), "\r\n", "\n"))

	switch id.Type {
	case specid.Artist:
		err = artistinfocache.SetManualBiography(c.dbc, id.Value, text)
	case specid.Album:
		err = albuminfocache.SetManualNotes(c.dbc, id.Value, text)
	default:
		return &Response{code: http.StatusBadRequest, err: "please provide the id of an artist or album"}
	}
	resp := &Response{redirect: fmt.Sprintf("/admin/edit_description?id=%s", id)}
	switch {
	case err != nil:
		resp.flashW = []string{fmt.Sprintf("couldn't save description: %v", err)}
	case text == "":
		resp.flashN = []string{"saved without a description, so it comes from last.fm"}
	default:
		resp.flashN = []string{"description saved"}
	}
	return resp
}

// currentDescription returns the description like clients get it.
func (c *Controller) currentDescription(id specid.ID) (string, bool, error) {
	if id.Type == specid.Artist {
		var info db.ArtistInfo
		if err := c.dbc.Find(&info, "id=?", id.Value).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return "", false, fmt.Errorf("find artist info: %w", err)
		}
		return artistinfocache.Biography(&info), info.Manual, nil
	}
	var info db.AlbumInfo
	if err := c.dbc.Find(&info, "id=?", id.Value).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false, fmt.Errorf("find album info: %w", err)
	}
	return albuminfocache.Notes(&info), info.Manual, nil
}

func (c *Controller) descriptionMatchesByID(id specid.ID) ([]*descriptionMatch, error) {
	switch id.Type {
	case specid.Artist:
		return c.findArtists(c.dbc.Where("artists.id=?", id.Value))
	case specid.Album:
		return c.findAlbums(c.dbc.Where("albums.id=? AND tag_title<>''", id.Value))
	default:
		return nil, nil
	}
}

func (c *Controller) artistMatches(artist string) ([]*descriptionMatch, error) {
	return c.findArtists(c.dbc.Where(
		"name COLLATE NOCASE IN (?) OR name_u_dec COLLATE NOCASE IN (?)", spellings(artist), spellings(artist)))
}

func (c *Controller) albumMatches(artist, album string) ([]*descriptionMatch, error) {
	matches, err := c.findAlbums(c.dbc.Where(
		"tag_title COLLATE NOCASE IN (?) OR tag_title_u_dec COLLATE NOCASE IN (?)", spellings(album), spellings(album)))
	if err != nil {
		return nil, err
	}
	// there is no plain spelling of whole credits in the db, so compare them here
	return slices.DeleteFunc(matches, func(match *descriptionMatch) bool {
		return !slices.ContainsFunc(match.credits, func(credit string) bool {
			return strings.EqualFold(credit, artist) || strings.EqualFold(plainSpelling(credit), plainSpelling(artist))
		})
	}), nil
}

func (c *Controller) findArtists(q *gorm.DB) ([]*descriptionMatch, error) {
	var rows []struct {
		ID, Albums, Tracks int
		Name               string
	}
	if err := q.
		Table("artists").
		Select(`id, name,
			(SELECT count(*) FROM album_credits WHERE artist_id=artists.id AND role=?) albums,
			(SELECT count(DISTINCT track_id) FROM track_credits WHERE artist_id=artists.id) tracks`, db.RoleAlbumArtist).
		Order("albums DESC, tracks DESC, id").
		Scan(&rows).
		Error; err != nil {
		return nil, fmt.Errorf("find artists: %w", err)
	}
	matches := make([]*descriptionMatch, 0, len(rows))
	for _, row := range rows {
		matches = append(matches, &descriptionMatch{
			ID:     specid.ID{Type: specid.Artist, Value: row.ID},
			Name:   row.Name,
			Detail: fmt.Sprintf("albums: %d, tracks: %d", row.Albums, row.Tracks),
			artist: row.Name,
		})
	}
	return matches, nil
}

func (c *Controller) findAlbums(q *gorm.DB) ([]*descriptionMatch, error) {
	var albums []*db.Album
	if err := q.Preload("Credits", "role=?", db.RoleAlbumArtist).Preload("Credits.Artist").Order("left_path, right_path").Find(&albums).Error; err != nil {
		return nil, fmt.Errorf("find albums: %w", err)
	}
	matches := make([]*descriptionMatch, 0, len(albums))
	for _, album := range albums {
		credits := []string{album.TagAlbumArtist, album.TagAlbumArtistCredit}
		for _, credit := range album.Credits {
			credits = append(credits, credit.Artist.Name)
		}
		matches = append(matches, &descriptionMatch{
			ID:      *album.SID(),
			Name:    album.TagTitle,
			Detail:  fmt.Sprintf("by %s, in %s", album.TagAlbumArtist, path.Join(album.LeftPath, album.RightPath)),
			artist:  album.TagAlbumArtist,
			album:   album.TagTitle,
			credits: credits,
		})
	}
	return matches, nil
}

// spellings returns the name as it was typed, and in plain latin letters and punctuation like in
// the *_u_dec columns. phones like to type curly quotes, for example.
func spellings(name string) []string {
	return []string{name, plainSpelling(name)}
}

func plainSpelling(name string) string {
	return cmp.Or(unidecode.Unidecode(name), name)
}

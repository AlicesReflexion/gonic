package scanner

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.senan.xyz/gonic/db"
)

var ErrUnknownGenre = errors.New("unknown genre")

// SetManualGenres replaces the genres that an admin picked for an album, by their ids on Rate Your Music.
// its songs get them too, and scans keep them. call it in a transaction
func (s *Scanner) SetManualGenres(tx *db.DB, albumID int, rymIDs []int) error {
	var names []string
	if err := tx.Table(string(db.RYMGenres)).Where("id IN (?)", rymIDs).Order("id").Pluck("name", &names).Error; err != nil {
		return fmt.Errorf("find picked genres: %w", err)
	}
	if len(names) != len(rymIDs) {
		return ErrUnknownGenre
	}

	// what the album and its songs have from their tags
	type tagged struct {
		TrackID int
		Name    string
	}
	var albumTags []tagged
	if err := tx.Table("album_genres").Select("genres.name").Joins("JOIN genres ON genres.id=genre_id").
		Where("album_id=?", albumID).Where(db.GenreFromTags).Order("genres.id").Scan(&albumTags).Error; err != nil {
		return fmt.Errorf("find genres of album: %w", err)
	}
	var trackTags []tagged
	if err := tx.Table("tracks").Select("tracks.id AS track_id, coalesce(genres.name, '') AS name").
		Joins("LEFT JOIN track_genres ON track_genres.track_id=tracks.id AND "+db.GenreFromTags).
		Joins("LEFT JOIN genres ON genres.id=genre_id").
		Where("album_id=?", albumID).Order("tracks.id, genres.id").Scan(&trackTags).Error; err != nil {
		return fmt.Errorf("find genres of songs: %w", err)
	}

	albumNames := make([]string, 0, len(albumTags))
	for _, tag := range albumTags {
		albumNames = append(albumNames, tag.Name)
	}
	rows, err := s.genreRows(tx, names, albumNames)
	if err != nil {
		return err
	}
	if err := populateAlbumGenres(tx, albumID, rows); err != nil {
		return err
	}
	trackNames := map[int][]string{} // with an empty name if it has none
	for _, tag := range trackTags {
		trackNames[tag.TrackID] = append(trackNames[tag.TrackID], tag.Name)
	}
	for trackID, tagNames := range trackNames {
		rows, err := s.genreRows(tx, names, tagNames)
		if err != nil {
			return err
		}
		if err := populateTrackGenres(tx, trackID, rows); err != nil {
			return err
		}
	}

	// like a scan does, so that clients don't list what was only there because of the old ones
	if err := tx.Exec(`DELETE FROM genres WHERE id NOT IN (SELECT genre_id FROM album_genres)
		AND id NOT IN (SELECT genre_id FROM track_genres)`).Error; err != nil {
		return fmt.Errorf("delete unused genres: %w", err)
	}
	return nil
}

func manualGenres(tx *db.DB, albumID int) ([]string, error) {
	var names []string
	err := tx.Table("album_genres").Joins("JOIN genres ON genres.id=genre_id").
		Where("album_id=? AND manual", albumID).Order("genres.id").Pluck("name", &names).Error
	return names, err
}

//nolint:gochecknoglobals
var genreColumns = []string{"genre_id", "inherited", "manual", "tagged"}

// genreRows returns what an album or a track gets in genreColumns
func (s *Scanner) genreRows(tx *db.DB, manual, tagged []string) ([][]any, error) {
	names, inherited, err := s.withInheritedGenres(tx, slices.Concat(manual, tagged))
	if err != nil {
		return nil, fmt.Errorf("get inherited genres: %w", err)
	}

	manualIDs, err := populateGenres(tx, names[:len(manual)])
	if err != nil {
		return nil, err
	}
	taggedIDs, err := populateGenres(tx, names[len(manual):])
	if err != nil {
		return nil, err
	}
	inheritedIDs, err := populateGenres(tx, inherited)
	if err != nil {
		return nil, err
	}

	var rows [][]any
	seen := map[int]struct{}{}
	add := func(id int, isInherited, isManual, isTagged bool) {
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		rows = append(rows, []any{id, isInherited, isManual, isTagged})
	}
	for _, id := range manualIDs {
		add(id, false, true, slices.Contains(taggedIDs, id))
	}
	for _, id := range taggedIDs {
		add(id, false, false, false)
	}
	for _, id := range inheritedIDs {
		add(id, true, false, false)
	}
	return rows, nil
}

// withInheritedGenres returns the genres, and those that they are a part of
func (s *Scanner) withInheritedGenres(tx *db.DB, tagged []string) ([]string, []string, error) {
	if len(s.genreTree) == 0 {
		s.rymGenreTreeMu.Lock()
		defer s.rymGenreTreeMu.Unlock()
		if s.rymGenreTree == nil {
			tree, err := tx.GetGenreTree()
			if err != nil {
				return nil, nil, fmt.Errorf("get genre tree: %w", err)
			}
			s.rymGenreTree = tree
		}
		names := make([]string, 0, len(tagged))
		for _, name := range tagged {
			names = append(names, s.rymGenreTree.Name(strings.TrimSpace(name)))
		}
		return names, s.rymGenreTree.Ancestors(names), nil
	}

	direct := map[string]struct{}{}
	for _, name := range tagged {
		direct[name] = struct{}{}
	}
	var inherited []string
	for parent, descendants := range s.genreTree {
		if _, ok := direct[parent]; ok {
			continue
		}
		for _, desc := range descendants {
			if _, ok := direct[desc]; ok {
				inherited = append(inherited, parent)
				break
			}
		}
	}
	return tagged, inherited, nil
}

func populateGenres(tx *db.DB, names []string) ([]int, error) {
	var filteredNames []string
	for _, name := range names {
		if clean := strings.TrimSpace(name); clean != "" {
			filteredNames = append(filteredNames, clean)
		}
	}
	if len(filteredNames) == 0 {
		return []int{}, nil
	}
	var ids []int
	for _, name := range filteredNames {
		var genre db.Genre
		if err := tx.FirstOrCreate(&genre, db.Genre{Name: name}).Error; err != nil {
			return nil, fmt.Errorf("find or create genre: %w", err)
		}
		ids = append(ids, genre.ID)
	}
	return ids, nil
}

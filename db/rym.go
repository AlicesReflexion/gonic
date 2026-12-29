package db

import (
	"cmp"
	"embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/jinzhu/gorm"
)

// the lists that people pick from on Rate Your Music, as of 2026-12-29. a line has the id there, the
// name, and the ids of the parents.
//
//   - genres: https://rateyourmusic.com/genres/, and the few that are only in the filters of the
//     charts, as they are about to become descriptors. but not the category that holds those
//   - descriptors: the filters of https://rateyourmusic.com/charts/
//
//go:embed rym_genres.tsv rym_descriptors.tsv
var rymFS embed.FS

// RYMList is a list from Rate Your Music. it's a tree, except that an entry can have several parents.
// the entries are in the table of that name, and their parents in the one that ends with _parents
type RYMList string

const (
	RYMGenres      RYMList = "rym_genres"
	RYMDescriptors RYMList = "rym_descriptors"
)

type RYMEntry struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Parents []int  `json:"parents"` // empty for the top of the tree
}

// GetRYMList returns all entries, sorted by id
func (db *DB) GetRYMList(list RYMList) ([]*RYMEntry, error) {
	rows, err := db.Raw(fmt.Sprintf(`SELECT id, name, (SELECT json_group_array(parent_id ORDER BY parent_id)
		FROM %[1]s_parents WHERE child_id=%[1]s.id) FROM %[1]s ORDER BY id`, list)).Rows()
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()
	var entries []*RYMEntry
	for rows.Next() {
		var entry RYMEntry
		var parents string
		if err := rows.Scan(&entry.ID, &entry.Name, &parents); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		if err := json.Unmarshal([]byte(parents), &entry.Parents); err != nil {
			return nil, fmt.Errorf("parse parents: %w", err)
		}
		entries = append(entries, &entry)
	}
	return entries, rows.Err()
}

// GenreTree knows what a genre is a part of. European Free Jazz is Free Jazz, Avant-Garde Jazz and Jazz
type GenreTree struct {
	names     map[string]string   // by lowercase name
	ancestors map[string][]string // nearest first
}

func (db *DB) GetGenreTree() (*GenreTree, error) {
	entries, err := db.GetRYMList(RYMGenres)
	if err != nil {
		return nil, err
	}
	byID := make(map[int]*RYMEntry, len(entries))
	for _, entry := range entries {
		byID[entry.ID] = entry
	}
	tree := &GenreTree{names: make(map[string]string, len(entries)), ancestors: make(map[string][]string, len(entries))}
	for _, entry := range entries {
		var names []string
		seen := map[int]struct{}{entry.ID: {}}
		queue := entry.Parents
		for len(queue) > 0 {
			id := queue[0]
			queue = queue[1:]
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			names = append(names, byID[id].Name)
			queue = append(queue[:len(queue):len(queue)], byID[id].Parents...)
		}
		tree.names[strings.ToLower(entry.Name)] = entry.Name
		tree.ancestors[entry.Name] = names
	}
	return tree, nil
}

// Name returns how the tree spells a genre. files have both "Post-Rock" and "Post-rock", which would
// be two genres otherwise. those that aren't in the tree stay as they are
func (t *GenreTree) Name(name string) string {
	return cmp.Or(t.names[strings.ToLower(name)], name)
}

// Ancestors returns what the genres are a part of, without those that are among them already. the
// names have to be from Name
func (t *GenreTree) Ancestors(names []string) []string {
	seen := map[string]struct{}{}
	for _, name := range names {
		seen[name] = struct{}{}
	}
	var ret []string
	for _, name := range names {
		for _, ancestor := range t.ancestors[name] {
			if _, ok := seen[ancestor]; !ok {
				seen[ancestor] = struct{}{}
				ret = append(ret, ancestor)
			}
		}
	}
	return ret
}

// SetAlbumDescriptors replaces the descriptors of an album. call it in a transaction
func (db *DB) SetAlbumDescriptors(albumID int, descriptorIDs []int) error {
	if err := db.Exec(`DELETE FROM album_descriptors WHERE album_id=?`, albumID).Error; err != nil {
		return fmt.Errorf("delete old descriptors: %w", err)
	}
	if err := db.InsertBulkLeftMany("album_descriptors", []string{"album_id", "descriptor_id"}, albumID, descriptorIDs); err != nil {
		return fmt.Errorf("insert descriptors: %w", err)
	}
	return nil
}

// createRYMList adds the tables of a list, and fills them from the embedded file
func createRYMList(tx *gorm.DB, list RYMList) error {
	file, err := rymFS.ReadFile(string(list) + ".tsv")
	if err != nil {
		return err
	}
	entries, err := parseRYMList(string(file))
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	entriesJSON, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	for _, stmt := range []string{
		`CREATE TABLE %[1]s (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE COLLATE NOCASE)`,
		`CREATE TABLE %[1]s_parents (
			child_id INTEGER NOT NULL REFERENCES %[1]s(id) ON DELETE CASCADE,
			parent_id INTEGER NOT NULL REFERENCES %[1]s(id) ON DELETE CASCADE,
			PRIMARY KEY (child_id, parent_id)
		) WITHOUT ROWID`,
		`CREATE INDEX idx_%[1]s_parents_parent_id ON %[1]s_parents (parent_id)`,
	} {
		if err := tx.Exec(fmt.Sprintf(stmt, list)).Error; err != nil {
			return fmt.Errorf("create tables: %w", err)
		}
	}
	if err := tx.Exec(fmt.Sprintf(`INSERT INTO %s SELECT value->>'id', value->>'name' FROM json_each(?)`, list),
		string(entriesJSON)).Error; err != nil {
		return fmt.Errorf("insert entries: %w", err)
	}
	if err := tx.Exec(fmt.Sprintf(`INSERT INTO %s_parents SELECT entry.value->>'id', parent.value
		FROM json_each(?) entry, json_each(entry.value, '$.parents') parent`, list),
		string(entriesJSON)).Error; err != nil {
		return fmt.Errorf("insert parents: %w", err)
	}
	return nil
}

func parseRYMList(file string) ([]*RYMEntry, error) {
	var entries []*RYMEntry
	for line := range strings.Lines(file) {
		fields := strings.Split(strings.TrimRight(line, "\r\n"), "\t") // git can add the \r
		if len(fields) != 3 {
			return nil, fmt.Errorf("expected 3 fields: %q", line)
		}
		id, err := strconv.Atoi(fields[0])
		if err != nil {
			return nil, fmt.Errorf("parse id: %w", err)
		}
		entry := &RYMEntry{ID: id, Name: fields[1], Parents: []int{}}
		for parent := range strings.SplitSeq(fields[2], ",") {
			if parent == "" {
				continue
			}
			parentID, err := strconv.Atoi(parent)
			if err != nil {
				return nil, fmt.Errorf("parse parent: %w", err)
			}
			entry.Parents = append(entry.Parents, parentID)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

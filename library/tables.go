package library

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
)

// table is a kind of row as clients see it. the first column is always its ID in Subsonic, made from
// idPrefix and the integer key
type table struct {
	kind     db.LibraryKind
	name     string
	idPrefix string
	ofUser   bool // rows belong to a user, whose ID is %d in from and where

	key     string // SQL expression
	columns []column
	from    string
	where   string
}

// column is an SQL expression for a piece of JSON, or a number, or null. unless there is a convert
// func, which makes the JSON from any value other than null
type column struct {
	name    string
	expr    string
	convert func([]byte) []byte
}

// artistRef is an artist's ID, or the ID and the name to show if the artist is credited by another
// one. so songs and albums don't change along with their artists
const artistRef = `iif(coalesce(c.credited_as, '')='',
	json_quote('ar-'||c.artist_id), json_array('ar-'||c.artist_id, c.credited_as))`

const hasGain = `(tracks.replay_gain_track_gain<>0 OR tracks.replay_gain_album_gain<>0)`

func newTables(musicFolders []MusicFolder) []*table {
	musicFolder := func(rootDir []byte) []byte {
		i := slices.IndexFunc(musicFolders, func(f MusicFolder) bool { return f.Path == string(rootDir) })
		return strconv.AppendInt(nil, int64(i), 10)
	}
	starred := column{"starred", `CAST(round(unixepoch(s.star_date, 'subsec')*1000) AS INTEGER)`, nil}
	rating := column{"rating", `coalesce(r.rating, 0)`, nil}

	return append([]*table{
		{
			kind: db.LibraryAlbum, name: "albums", idPrefix: "al-", key: "albums.id",
			columns: []column{
				{"name", `json_quote(coalesce(albums.tag_title, ''))`, nil},
				{"nameLatin", `json_quote(nullif(albums.tag_title_u_dec, ''))`, nil},
				{"artists", `(SELECT json_group_array(json(` + artistRef + `) ORDER BY c.artist_id) FROM album_credits c
					WHERE c.album_id=albums.id AND c.role='albumartist')`, nil},
				{"created", `CAST(round(unixepoch(albums.created_at, 'subsec')*1000) AS INTEGER)`, nil},
				{"year", `nullif(albums.tag_year, 0)`, nil},
				{"genres", `(SELECT json_group_array(genres.name ORDER BY album_genres.inherited, album_genres.manual DESC, genres.id) FROM album_genres
					JOIN genres ON genres.id=album_genres.genre_id
					WHERE album_genres.album_id=albums.id)`, nil},
				{"lastFmGenres", `(SELECT nullif(last_fm_genres, '') FROM album_infos WHERE album_infos.id=albums.id
					AND NOT EXISTS (SELECT 1 FROM album_genres WHERE album_genres.album_id=albums.id AND manual))`, cleanGenres},
				{"songCount", `(SELECT count(*) FROM tracks WHERE tracks.album_id=albums.id)`, nil},
				{"duration", `(SELECT coalesce(sum(length), 0) FROM tracks WHERE tracks.album_id=albums.id)`, nil},
				{"coverArt", `json_quote(CASE
					WHEN albums.cover<>'' THEN 'al-'||albums.id
					WHEN albums.embedded_cover_track_id IS NOT NULL THEN 'tr-'||albums.embedded_cover_track_id
				END)`, nil},
				{"animatedCoverArt", `json_quote(CASE
					WHEN albums.animated_cover_version<>'' THEN 'al-'||albums.id||'-anim-'||albums.animated_cover_version
				END)`, nil},
				{"releaseTypes", `coalesce(albums.tag_release_type, '')`, releaseTypes},
				{"recordLabels", `(SELECT json_group_array(label ORDER BY label) FROM album_labels
					WHERE album_labels.album_id=albums.id)`, nil},
				{"discTitles", `(SELECT json_group_array(json_array(disc_number, title) ORDER BY disc_number) FROM album_disc_titles
					WHERE album_disc_titles.album_id=albums.id)`, nil},
				{"version", `json_quote(nullif(albums.tag_version, ''))`, nil},
				{"path", `json_quote(coalesce(albums.left_path, '')||albums.right_path)`, nil},
				{"musicFolder", `coalesce(albums.root_dir, '')`, musicFolder},
			},
			from:  `albums`,
			where: `EXISTS (SELECT 1 FROM tracks WHERE tracks.album_id=albums.id)`,
		},
		{
			kind: db.LibraryArtist, name: "artists", idPrefix: "ar-", key: "artists.id",
			columns: []column{
				{"name", `json_quote(artists.name)`, nil},
				{"nameLatin", `json_quote(nullif(artists.name_u_dec, ''))`, nil},
				{"sortName", `json_quote(nullif(artists.sort_name, ''))`, nil},
				{"sortNameLatin", `json_quote(nullif(artists.sort_name_u_dec, ''))`, nil},
				{"albumCount", `(SELECT count(*) FROM album_credits c WHERE c.artist_id=artists.id AND c.role='albumartist')`, nil},
				{"roles", `(SELECT json_group_array(role ORDER BY role) FROM (
					SELECT role FROM album_credits WHERE artist_id=artists.id
					UNION
					SELECT role FROM track_credits WHERE artist_id=artists.id
				))`, nil},
				{"coverArt", `json_quote(coalesce(
					(SELECT 'ar-'||id FROM artist_infos WHERE artist_infos.id=artists.id AND image_url<>''),
					'al-'||` + spec.ArtistCoverAlbumID + `
				))`, nil},
			},
			from:  `artists`,
			where: `1`,
		},
		{
			kind: db.LibrarySong, name: "songs", idPrefix: "tr-", key: "tracks.id",
			columns: []column{
				{"albumId", `json_quote('al-'||tracks.album_id)`, nil},
				{"title", `json_quote(coalesce(nullif(tracks.tag_title, ''), tracks.filename))`, nil},
				{"titleLatin", `json_quote(nullif(tracks.tag_title_u_dec, ''))`, nil},
				{"artists", `(SELECT json_group_array(json(` + artistRef + `) ORDER BY c.artist_id) FROM track_credits c
					WHERE c.track_id=tracks.id AND c.role='artist')`, nil},
				{"contributors", `(SELECT json_group_array(json_array(c.role, json(` + artistRef + `)) ORDER BY c.role, c.artist_id) FROM track_credits c
					WHERE c.track_id=tracks.id AND c.role NOT IN ('artist', 'albumartist'))`, nil},
				{"track", `nullif(tracks.tag_track_number, 0)`, nil},
				{"discNumber", `nullif(tracks.tag_disc_number, 0)`, nil},
				{"year", `nullif(tracks.tag_year, 0)`, nil},
				{"genres", `(SELECT json_group_array(genres.name ORDER BY track_genres.inherited, track_genres.manual DESC, genres.id) FROM track_genres
					JOIN genres ON genres.id=track_genres.genre_id
					WHERE track_genres.track_id=tracks.id)`, nil},
				{"duration", `coalesce(tracks.length, 0)`, nil},
				{"bitRate", `coalesce(tracks.bitrate, 0)`, nil},
				{"size", `coalesce(tracks.size, 0)`, nil},
				{"contentType", `tracks.filename`, audioMIME},
				{"filename", `json_quote(tracks.filename)`, nil},
				{"created", `CAST(round(unixepoch(tracks.created_at, 'subsec')*1000) AS INTEGER)`, nil},
				{"ownCoverArt", `iif(tracks.has_embedded_cover, 'true', 'false')`, nil},
				{"trackGain", `iif(` + hasGain + `, tracks.replay_gain_track_gain, NULL)`, formatFloat32},
				{"trackPeak", `iif(` + hasGain + `, tracks.replay_gain_track_peak, NULL)`, formatFloat32},
				{"albumGain", `iif(` + hasGain + `, tracks.replay_gain_album_gain, NULL)`, formatFloat32},
				{"albumPeak", `iif(` + hasGain + `, tracks.replay_gain_album_peak, NULL)`, formatFloat32},
			},
			from:  `tracks`,
			where: `1`,
		},
		{
			// genres have no ID in Subsonic, where songs and albums know them by name
			kind: db.LibraryGenre, name: "genres", idPrefix: "ge-", key: "genres.id",
			columns: []column{
				{"name", `json_quote(genres.name)`, nil},
				{"albumCount", `(SELECT count(*) FROM album_genres WHERE genre_id=genres.id)`, nil},
				{"songCount", `(SELECT count(*) FROM track_genres WHERE genre_id=genres.id)`, nil},
			},
			from:  `genres`,
			where: `1`,
		},
		{
			// see package relations
			kind: db.LibraryRelation, name: "relations", idPrefix: "re-", key: "song_links.id",
			columns: []column{
				{"from", `json_quote('tr-'||from_id)`, nil},
				{"type", `json_quote(type)`, nil},
				{"to", `json_quote('tr-'||to_id)`, nil},
			},
			from:  `song_links`,
			where: `1`,
		},
		{
			kind: db.LibraryUserAlbum, name: "userAlbums", idPrefix: "al-", key: "albums.id", ofUser: true,
			columns: []column{starred, rating},
			from: `albums
				LEFT JOIN album_stars s ON s.user_id=%[1]d AND s.album_id=albums.id
				LEFT JOIN album_ratings r ON r.user_id=%[1]d AND r.album_id=albums.id`,
			where: `(s.album_id IS NOT NULL OR r.album_id IS NOT NULL)`,
		},
		{
			kind: db.LibraryUserArtist, name: "userArtists", idPrefix: "ar-", key: "artists.id", ofUser: true,
			columns: []column{starred, rating},
			from: `artists
				LEFT JOIN artist_stars s ON s.user_id=%[1]d AND s.artist_id=artists.id
				LEFT JOIN artist_ratings r ON r.user_id=%[1]d AND r.artist_id=artists.id`,
			where: `(s.artist_id IS NOT NULL OR r.artist_id IS NOT NULL)`,
		},
		{
			kind: db.LibraryUserSong, name: "userSongs", idPrefix: "tr-", key: "tracks.id", ofUser: true,
			columns: []column{
				starred, rating,
				{"playCount", `coalesce(p.count, 0)`, formatFloat32},
				{"playDuration", `coalesce(p.length, 0)`, nil},
				{"played", `CAST(round(unixepoch(p.time, 'subsec')*1000) AS INTEGER)`, nil},
			},
			from: `tracks
				LEFT JOIN track_stars s ON s.user_id=%[1]d AND s.track_id=tracks.id
				LEFT JOIN track_ratings r ON r.user_id=%[1]d AND r.track_id=tracks.id
				LEFT JOIN track_plays p ON p.user_id=%[1]d AND p.track_id=tracks.id`,
			where: `(s.track_id IS NOT NULL OR r.track_id IS NOT NULL OR p.track_id IS NOT NULL)`,
		},
	}, classicalTables()...)
}

// query selects the rows whose keys are in a JSON list
func (t *table) query(userID int) string {
	var query strings.Builder
	query.WriteString("SELECT " + t.key)
	for _, c := range t.columns {
		query.WriteString(",\n" + c.expr)
	}
	from := t.from
	if t.ofUser {
		from = fmt.Sprintf(from, userID)
	}
	fmt.Fprintf(&query, "\nFROM %s WHERE %s AND %s IN (SELECT value FROM json_each(?))", from, t.where, t.key)
	return query.String()
}

// id is how Subsonic calls a row
func (t *table) id(key int) string {
	return t.idPrefix + strconv.Itoa(key)
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// load returns the bodies of those rows that exist. a body is the JSON of every column, with
// bodySep in between
func (t *table) load(ctx context.Context, q querier, userID int, keys []int) (map[int][]byte, error) {
	res, err := q.QueryContext(ctx, t.query(userID), jsonList(keys))
	if err != nil {
		return nil, fmt.Errorf("query %s: %w", t.name, err)
	}
	defer res.Close()

	var key int
	cells := make([]sql.RawBytes, len(t.columns))
	dest := []any{&key}
	for i := range cells {
		dest = append(dest, &cells[i])
	}
	ret := make(map[int][]byte, len(keys))
	for res.Next() {
		if err := res.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scan %s: %w", t.name, err)
		}
		body := appendString(nil, t.id(key))
		for i, cell := range cells {
			value := []byte(cell)
			if cell == nil {
				value = []byte("null")
			} else if convert := t.columns[i].convert; convert != nil {
				value = convert(cell)
			}
			body = append(body, bodySep)
			body = append(body, value...)
		}
		// tags can hold anything, but JSON and websockets are strict about UTF-8
		if !utf8.Valid(body) {
			body = bytes.ToValidUTF8(body, []byte("\uFFFD"))
		}
		ret[key] = body
	}
	return ret, res.Err()
}

// bodySep can't be part of JSON unless it is indented
const bodySep = '\n'

// cleanGenres does what getAlbum does to genres from Last.fm
func cleanGenres(v []byte) []byte {
	var genres []string
	seen := map[string]struct{}{}
	for genre := range strings.SplitSeq(string(v), ";") {
		genre = strings.TrimSpace(genre)
		key := strings.ToLower(genre)
		if _, ok := seen[key]; ok || genre == "" {
			continue
		}
		seen[key] = struct{}{}
		genres = append(genres, genre)
	}
	return appendList(nil, genres)
}

func releaseTypes(v []byte) []byte {
	return appendList(nil, spec.FormatReleaseTypes(string(v)))
}

func audioMIME(v []byte) []byte {
	return appendString(nil, db.AudioMIME(string(v)))
}

func appendList(dst []byte, list []string) []byte {
	dst = append(dst, '[')
	for i, v := range list {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendString(dst, v)
	}
	return append(dst, ']')
}

func appendString(dst []byte, v string) []byte {
	dst, _ = jsontext.AppendQuote(dst, strings.ToValidUTF8(v, "\uFFFD"))
	return dst
}

// formatFloat32 undoes what storing a float32 as a float64 did to its digits
func formatFloat32(v []byte) []byte {
	f, err := strconv.ParseFloat(string(v), 32)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return []byte("null") // tags can have those, but JSON can't
	}
	return strconv.AppendFloat(nil, f, 'f', -1, 32)
}

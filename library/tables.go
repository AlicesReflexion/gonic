package library

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
)

// table is a kind of row as clients see it. every column of its query is a piece of JSON, or a
// number, or null, except for those with a convert func. the first is the integer key of the row,
// which clients see as an ID with idPrefix.
//
// queries end in a WHERE clause, so that a list of keys can be added to them. %d is the user ID.
type table struct {
	kind     db.LibraryKind
	name     string
	idPrefix string
	key      string
	ofUser   bool
	query    string
	convert  map[string]func([]byte) []byte
}

// artistRef is an artist's ID, or the ID and the name to show if the artist is credited by another
// one. so songs and albums don't change along with their artists
const artistRef = `iif(coalesce(c.credited_as, '')='',
	json_quote('ar-'||c.artist_id), json_array('ar-'||c.artist_id, c.credited_as))`

const (
	starredColumn = `CAST(round(unixepoch(s.star_date, 'subsec')*1000) AS INTEGER) AS starred`
	ratingColumn  = `coalesce(r.rating, 0) AS rating`
)

func newTables(musicDirs []string) []*table {
	return []*table{
		{
			kind: db.LibraryAlbum, name: "albums", idPrefix: "al-", key: "albums.id",
			query: `SELECT albums.id,
				json_quote(coalesce(albums.tag_title, '')) AS name,
				json_quote(nullif(albums.tag_title_u_dec, '')) AS nameLatin,
				(SELECT json_group_array(json(` + artistRef + `) ORDER BY c.artist_id) FROM album_credits c
					WHERE c.album_id=albums.id AND c.role='albumartist') AS artists,
				CAST(round(unixepoch(albums.created_at, 'subsec')*1000) AS INTEGER) AS created,
				nullif(albums.tag_year, 0) AS year,
				(SELECT json_group_array(genres.name ORDER BY genres.id) FROM album_genres
					JOIN genres ON genres.id=album_genres.genre_id
					WHERE album_genres.album_id=albums.id) AS genres,
				(SELECT nullif(last_fm_genres, '') FROM album_infos WHERE album_infos.id=albums.id) AS lastFmGenres,
				(SELECT count(*) FROM tracks WHERE tracks.album_id=albums.id) AS songCount,
				(SELECT coalesce(sum(length), 0) FROM tracks WHERE tracks.album_id=albums.id) AS duration,
				json_quote(CASE
					WHEN albums.cover<>'' THEN 'al-'||albums.id
					WHEN albums.embedded_cover_track_id IS NOT NULL THEN 'tr-'||albums.embedded_cover_track_id
				END) AS coverArt,
				json_quote(CASE
					WHEN albums.animated_cover_version<>'' THEN 'al-'||albums.id||'-anim-'||albums.animated_cover_version
				END) AS animatedCoverArt,
				coalesce(albums.tag_release_type, '') AS releaseTypes,
				(SELECT json_group_array(label ORDER BY label) FROM album_labels
					WHERE album_labels.album_id=albums.id) AS recordLabels,
				(SELECT json_group_array(json_array(disc_number, title) ORDER BY disc_number) FROM album_disc_titles
					WHERE album_disc_titles.album_id=albums.id) AS discTitles,
				json_quote(nullif(albums.tag_version, '')) AS version,
				json_quote(coalesce(albums.left_path, '')||albums.right_path) AS path,
				albums.root_dir AS musicFolder
				FROM albums WHERE EXISTS (SELECT 1 FROM tracks WHERE tracks.album_id=albums.id)`,
			convert: map[string]func([]byte) []byte{
				"lastFmGenres": func(v []byte) []byte { return appendList(cleanGenres(string(v))) },
				"releaseTypes": func(v []byte) []byte { return appendList(spec.FormatReleaseTypes(string(v))) },
				"musicFolder":  func(v []byte) []byte { return strconv.AppendInt(nil, int64(slices.Index(musicDirs, string(v))), 10) },
			},
		},
		{
			kind: db.LibraryArtist, name: "artists", idPrefix: "ar-", key: "artists.id",
			query: `SELECT artists.id,
				json_quote(artists.name) AS name,
				json_quote(nullif(artists.name_u_dec, '')) AS nameLatin,
				json_quote(nullif(artists.sort_name, '')) AS sortName,
				json_quote(nullif(artists.sort_name_u_dec, '')) AS sortNameLatin,
				(SELECT count(*) FROM album_credits c WHERE c.artist_id=artists.id AND c.role='albumartist') AS albumCount,
				(SELECT json_group_array(role ORDER BY role) FROM (
					SELECT role FROM album_credits WHERE artist_id=artists.id
					UNION
					SELECT role FROM track_credits WHERE artist_id=artists.id
				)) AS roles,
				json_quote(coalesce(
					(SELECT 'ar-'||id FROM artist_infos WHERE artist_infos.id=artists.id AND image_url<>''),
					'al-'||` + spec.ArtistCoverAlbumID + `
				)) AS coverArt
				FROM artists WHERE 1`,
		},
		{
			kind: db.LibrarySong, name: "songs", idPrefix: "tr-", key: "tracks.id",
			query: `SELECT tracks.id,
				json_quote('al-'||tracks.album_id) AS albumId,
				json_quote(coalesce(nullif(tracks.tag_title, ''), tracks.filename)) AS title,
				json_quote(nullif(tracks.tag_title_u_dec, '')) AS titleLatin,
				(SELECT json_group_array(json(` + artistRef + `) ORDER BY c.artist_id) FROM track_credits c
					WHERE c.track_id=tracks.id AND c.role='artist') AS artists,
				(SELECT json_group_array(json_array(c.role, json(` + artistRef + `)) ORDER BY c.role, c.artist_id) FROM track_credits c
					WHERE c.track_id=tracks.id AND c.role NOT IN ('artist', 'albumartist')) AS contributors,
				nullif(tracks.tag_track_number, 0) AS track,
				nullif(tracks.tag_disc_number, 0) AS discNumber,
				nullif(tracks.tag_year, 0) AS year,
				(SELECT json_group_array(genres.name ORDER BY genres.id) FROM track_genres
					JOIN genres ON genres.id=track_genres.genre_id
					WHERE track_genres.track_id=tracks.id) AS genres,
				coalesce(tracks.length, 0) AS duration,
				coalesce(tracks.bitrate, 0) AS bitRate,
				coalesce(tracks.size, 0) AS size,
				tracks.filename AS contentType,
				json_quote(tracks.filename) AS filename,
				CAST(round(unixepoch(tracks.created_at, 'subsec')*1000) AS INTEGER) AS created,
				iif(tracks.has_embedded_cover, 'true', 'false') AS ownCoverArt,
				json_quote(nullif(tracks.tag_brainz_id, '')) AS musicBrainzId,
				iif(` + hasGain + `, tracks.replay_gain_track_gain, NULL) AS trackGain,
				iif(` + hasGain + `, tracks.replay_gain_track_peak, NULL) AS trackPeak,
				iif(` + hasGain + `, tracks.replay_gain_album_gain, NULL) AS albumGain,
				iif(` + hasGain + `, tracks.replay_gain_album_peak, NULL) AS albumPeak
				FROM tracks WHERE 1`,
			convert: map[string]func([]byte) []byte{
				"contentType": func(v []byte) []byte { return appendString(nil, []byte(db.AudioMIME(string(v)))) },
				"trackGain":   formatFloat32,
				"trackPeak":   formatFloat32,
				"albumGain":   formatFloat32,
				"albumPeak":   formatFloat32,
			},
		},
		{
			// genres have no ID in Subsonic, where songs and albums know them by name
			kind: db.LibraryGenre, name: "genres", idPrefix: "ge-", key: "genres.id",
			query: `SELECT genres.id,
				json_quote(genres.name) AS name,
				(SELECT count(*) FROM album_genres WHERE genre_id=genres.id) AS albumCount,
				(SELECT count(*) FROM track_genres WHERE genre_id=genres.id) AS songCount
				FROM genres WHERE 1`,
		},
		{
			kind: db.LibraryUserAlbum, name: "userAlbums", idPrefix: "al-", key: "albums.id", ofUser: true,
			query: `SELECT albums.id, ` + starredColumn + `, ` + ratingColumn + `
				FROM albums
				LEFT JOIN album_stars s ON s.user_id=%[1]d AND s.album_id=albums.id
				LEFT JOIN album_ratings r ON r.user_id=%[1]d AND r.album_id=albums.id
				WHERE (s.album_id IS NOT NULL OR r.album_id IS NOT NULL)`,
		},
		{
			kind: db.LibraryUserArtist, name: "userArtists", idPrefix: "ar-", key: "artists.id", ofUser: true,
			query: `SELECT artists.id, ` + starredColumn + `, ` + ratingColumn + `
				FROM artists
				LEFT JOIN artist_stars s ON s.user_id=%[1]d AND s.artist_id=artists.id
				LEFT JOIN artist_ratings r ON r.user_id=%[1]d AND r.artist_id=artists.id
				WHERE (s.artist_id IS NOT NULL OR r.artist_id IS NOT NULL)`,
		},
		{
			kind: db.LibraryUserSong, name: "userSongs", idPrefix: "tr-", key: "tracks.id", ofUser: true,
			query: `SELECT tracks.id, ` + starredColumn + `, ` + ratingColumn + `,
				coalesce(p.count, 0) AS playCount,
				coalesce(p.length, 0) AS playDuration,
				CAST(round(unixepoch(p.time, 'subsec')*1000) AS INTEGER) AS played
				FROM tracks
				LEFT JOIN track_stars s ON s.user_id=%[1]d AND s.track_id=tracks.id
				LEFT JOIN track_ratings r ON r.user_id=%[1]d AND r.track_id=tracks.id
				LEFT JOIN track_plays p ON p.user_id=%[1]d AND p.track_id=tracks.id
				WHERE (s.track_id IS NOT NULL OR r.track_id IS NOT NULL OR p.track_id IS NOT NULL)`,
			convert: map[string]func([]byte) []byte{"playCount": formatFloat32},
		},
	}
}

const hasGain = `(tracks.replay_gain_track_gain<>0 OR tracks.replay_gain_album_gain<>0)`

// rows holds the rows of a table as a JSON array for each column, which is smaller than an array of
// rows, and quicker to build and to parse
type rows struct {
	table   *table
	keys    []int
	hashes  []int64
	columns []string
	values  [][]byte // without the brackets around it
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// load reads the rows with the given keys, or all of them if keys is nil. those that don't exist
// are left out.
func (t *table) load(ctx context.Context, q querier, userID int, keys []int) (*rows, error) {
	query := t.query
	if t.ofUser {
		query = fmt.Sprintf(query, userID)
	}
	var args []any
	if keys != nil {
		query += ` AND ` + t.key + ` IN (SELECT value FROM json_each(?))`
		args = append(args, jsonList(keys))
	}
	query += ` ORDER BY ` + t.key

	res, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query %s: %w", t.name, err)
	}
	defer res.Close()

	columns, err := res.Columns()
	if err != nil {
		return nil, fmt.Errorf("columns of %s: %w", t.name, err)
	}
	columns[0] = "id"

	ret := &rows{table: t, columns: columns, values: make([][]byte, len(columns))}
	cells := make([]sql.RawBytes, len(columns))
	dest := make([]any, len(columns))
	for i := range cells {
		dest[i] = &cells[i]
	}
	hash := fnv.New64a()
	for res.Next() {
		if err := res.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scan %s: %w", t.name, err)
		}
		key, err := strconv.Atoi(string(cells[0]))
		if err != nil {
			return nil, fmt.Errorf("key of %s: %w", t.name, err)
		}
		hash.Reset()
		for i, cell := range cells {
			value := []byte(cell)
			switch convert := t.convert[columns[i]]; {
			case cell == nil:
				value = []byte("null")
			case i == 0:
				value = t.id(key)
			case convert != nil:
				value = convert(cell)
			}
			if len(ret.keys) > 0 {
				ret.values[i] = append(ret.values[i], ',')
			}
			start := len(ret.values[i])
			// tags can hold anything, but JSON and websockets are strict about UTF-8
			ret.values[i] = append(ret.values[i], bytes.ToValidUTF8(value, []byte("\uFFFD"))...)
			_, _ = hash.Write(ret.values[i][start:])
			_, _ = hash.Write([]byte{0})
		}
		ret.keys = append(ret.keys, key)
		ret.hashes = append(ret.hashes, int64(hash.Sum64()))
	}
	return ret, res.Err()
}

func (t *table) id(key int) []byte {
	return fmt.Appendf(nil, "%q", t.idPrefix+strconv.Itoa(key))
}

// cleanGenres does what getAlbum does to genres from Last.fm
func cleanGenres(list string) []string {
	var ret []string
	seen := map[string]struct{}{}
	for genre := range strings.SplitSeq(list, ";") {
		genre = strings.TrimSpace(genre)
		key := strings.ToLower(genre)
		if _, ok := seen[key]; ok || genre == "" {
			continue
		}
		seen[key] = struct{}{}
		ret = append(ret, genre)
	}
	return ret
}

func appendList(list []string) []byte {
	ret := []byte{'['}
	for i, v := range list {
		if i > 0 {
			ret = append(ret, ',')
		}
		ret = appendString(ret, []byte(v))
	}
	return append(ret, ']')
}

func appendString(dst, v []byte) []byte {
	dst, _ = jsontext.AppendQuote(dst, bytes.ToValidUTF8(v, []byte("\uFFFD")))
	return dst
}

// formatFloat32 undoes what storing a float32 as a float64 did to its digits
func formatFloat32(v []byte) []byte {
	f, err := strconv.ParseFloat(string(v), 64)
	if err != nil {
		return []byte("null")
	}
	return strconv.AppendFloat(nil, f, 'f', -1, 32)
}

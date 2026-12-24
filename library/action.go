package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/scrobble"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
)

var (
	// ErrInvalid is for actions that make no sense
	ErrInvalid = errors.New("invalid action")
	// ErrNotFound is for actions on something that isn't in the library anymore
	ErrNotFound = errors.New("not found")
)

// messageMaxAge is how long a client has to send a message again
const messageMaxAge = 90 * 24 * time.Hour

const (
	ActionStar       = "star"
	ActionUnstar     = "unstar"
	ActionRate       = "rate"
	ActionPlay       = "play"
	ActionNowPlaying = "nowPlaying"
)

// Action is something a user did, possibly a while ago
type Action struct {
	Type   string
	Item   specid.ID // an album, artist or track
	Rating int       // 0 to 5, for ActionRate
	Time   time.Time // when it happened. only ActionPlay has to have one
}

// Do stores an action. doing it again with the same message ID has no effect, so clients can send
// everything again they didn't get an answer for
func (l *Library) Do(ctx context.Context, user *db.User, messageID string, action Action) error {
	if messageID == "" {
		return fmt.Errorf("%w: no message ID", ErrInvalid)
	}
	now := time.Now()
	if action.Time.IsZero() {
		if action.Type == ActionPlay {
			return fmt.Errorf("%w: play without a time", ErrInvalid)
		}
		action.Time = now
	}
	if action.Time.After(now) {
		action.Time = now // the client's clock is ahead
	}

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// first, as a transaction has to start with a write. see syncSome
	res, err := tx.ExecContext(ctx, `INSERT INTO library_messages (user_id, id, created) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`,
		user.ID, messageID, now.UnixMilli())
	if err != nil {
		return fmt.Errorf("add message: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}

	switch action.Type {
	case ActionStar, ActionUnstar, ActionRate:
		err = setUserData(ctx, tx, user.ID, action)
	case ActionPlay, ActionNowPlaying:
		err = l.play(ctx, tx, user, action)
	default:
		err = fmt.Errorf("%w: unknown type %q", ErrInvalid, action.Type)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	l.scrobbles.Kick()
	select {
	case l.kick <- struct{}{}:
	default:
	}
	return nil
}

func setUserData(ctx context.Context, tx *sql.Tx, userID int, action Action) error {
	var table string
	switch action.Item.Type {
	case specid.Album:
		table = "album"
	case specid.Artist:
		table = "artist"
	case specid.Track:
		table = "track"
	default:
		return fmt.Errorf("%w: not an album, artist or song", ErrInvalid)
	}
	id := action.Item.Value

	var exists bool
	if err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %ss WHERE id=?)`, table), id).Scan(&exists); err != nil {
		return fmt.Errorf("find %s: %w", table, err)
	}
	if !exists {
		return fmt.Errorf("%s: %w", action.Item, ErrNotFound)
	}

	var err error
	switch {
	case action.Type == ActionStar:
		_, err = tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %[1]s_stars (user_id, %[1]s_id, star_date) VALUES (?, ?, ?)
			ON CONFLICT DO UPDATE SET star_date=excluded.star_date`, table), userID, id, action.Time)
	case action.Type == ActionUnstar:
		_, err = tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %[1]s_stars WHERE user_id=? AND %[1]s_id=?`, table), userID, id)
	case action.Rating == 0:
		_, err = tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %[1]s_ratings WHERE user_id=? AND %[1]s_id=?`, table), userID, id)
	case action.Rating >= 1 && action.Rating <= 5:
		_, err = tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %[1]s_ratings (user_id, %[1]s_id, rating) VALUES (?, ?, ?)
			ON CONFLICT DO UPDATE SET rating=excluded.rating`, table), userID, id, action.Rating)
	default:
		return fmt.Errorf("%w: rating %d", ErrInvalid, action.Rating)
	}
	if err != nil {
		return fmt.Errorf("%s %s: %w", action.Type, table, err)
	}
	return nil
}

// play does what the scrobble endpoint does, except that services are told later
func (l *Library) play(ctx context.Context, tx *sql.Tx, user *db.User, action Action) error {
	if action.Item.Type != specid.Track {
		return fmt.Errorf("%w: not a song", ErrInvalid)
	}
	id := action.Item.Value

	var track scrobble.Track
	var length int
	err := tx.QueryRowContext(ctx, `SELECT coalesce(tracks.tag_title, ''), coalesce(tracks.tag_track_artist, ''),
			coalesce(albums.tag_title, ''), coalesce(albums.tag_album_artist, ''),
			max(coalesce(tracks.tag_track_number, 0), 0), coalesce(tracks.length, 0),
			coalesce(tracks.tag_brainz_id, ''), coalesce(albums.tag_brainz_id, '')
			FROM tracks JOIN albums ON albums.id=tracks.album_id WHERE tracks.id=?`, id).
		Scan(&track.Track, &track.Artist, &track.Album, &track.AlbumArtist, &track.TrackNumber, &length, &track.MusicBrainzID, &track.MusicBrainzReleaseID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s: %w", action.Item, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("find track: %w", err)
	}
	track.Duration = time.Duration(length) * time.Second

	submission := action.Type == ActionPlay
	if err := SavePlay(ctx, tx, user.ID, id, length, action.Time, submission); err != nil {
		return fmt.Errorf("save play: %w", err)
	}
	if err := l.scrobbles.Add(ctx, tx, user, track, action.Time, submission); err != nil {
		return fmt.Errorf("queue scrobble: %w", err)
	}
	return nil
}

// SavePlay updates what is known about a user's plays of a track. it only counts as one if it is a
// submission, and not just playing now
func SavePlay(ctx context.Context, dbtx execer, userID, trackID, length int, stamp time.Time, submission bool) error {
	count := 0
	if submission {
		count = 1
	}
	_, err := dbtx.ExecContext(ctx, `INSERT INTO track_plays (user_id, track_id, time, count, length) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT DO UPDATE SET count=count+excluded.count, length=length+excluded.length,
			time=iif(unixepoch(excluded.time, 'subsec')>coalesce(unixepoch(time, 'subsec'), 0), excluded.time, time)`,
		userID, trackID, stamp, count, count*length)
	return err
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

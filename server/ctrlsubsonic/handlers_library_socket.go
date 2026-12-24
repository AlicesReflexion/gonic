package ctrlsubsonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/sync/errgroup"

	"go.senan.xyz/gonic/db"
	"go.senan.xyz/gonic/library"
	"go.senan.xyz/gonic/server/ctrlsubsonic/spec"
	"go.senan.xyz/gonic/server/ctrlsubsonic/specid"
)

const (
	socketAliveInterval = 25 * time.Second
	socketTimeout       = 20 * time.Second // to take a message, or to answer a ping
)

var errSocketUser = errors.New("user or password changed")

// ServeLibrarySocket sends changes of the library as they happen, and takes what the user does. the
// messages are described in the README of package library
func (c *Controller) ServeLibrarySocket(w http.ResponseWriter, r *http.Request) *spec.Response {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// any page can connect, but it has to know the password. there are no cookies involved
		InsecureSkipVerify: true,
		CompressionMode:    websocket.CompressionNoContextTakeover,
	})
	if err != nil {
		log.Printf("error accepting websocket: %v", err)
		return nil
	}
	defer conn.CloseNow() //nolint:errcheck

	s := &librarySocket{
		conn:      conn,
		library:   c.library,
		userCache: c.userCache,
		subscribe: make(chan string),
	}
	s.user.Store(r.Context().Value(CtxUser).(*db.User))
	if err := s.run(r.Context(), socketAliveInterval); websocket.CloseStatus(err) == -1 {
		log.Printf("library socket ended: %v", err) // and not because the client closed it
	}
	return nil
}

type librarySocket struct {
	conn      *websocket.Conn
	library   *library.Library
	userCache *db.UserCache
	user      atomic.Pointer[db.User]
	subscribe chan string // revisions
}

// run returns once any of its parts fails
func (s *librarySocket) run(ctx context.Context, aliveInterval time.Duration) error {
	errgrp, ctx := errgroup.WithContext(ctx)
	errgrp.Go(func() error { return s.receive(ctx) })
	errgrp.Go(func() error { return s.sendChanges(ctx) })
	errgrp.Go(func() error { return s.keepAlive(ctx, aliveInterval) })
	return errgrp.Wait()
}

func (s *librarySocket) send(ctx context.Context, message []byte) error {
	ctx, cancel := context.WithTimeout(ctx, socketTimeout)
	defer cancel()
	return s.conn.Write(ctx, websocket.MessageText, message)
}

func (s *librarySocket) sendJSON(ctx context.Context, message any) error {
	encoded, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("encode message: %w", err)
	}
	return s.send(ctx, encoded)
}

// sendChanges gets one page at a time, and only once the client took the last one. so it doesn't
// matter how slow the client is, or how much changes
func (s *librarySocket) sendChanges(ctx context.Context) error {
	var since string
	var subscribed, answered bool // the first answer comes even if nothing changed
	for {
		changed := s.library.Changed()
		more := false
		if subscribed {
			changes, err := s.library.Changes(ctx, s.user.Load().ID, since)
			switch {
			case errors.Is(err, library.ErrReset):
				if err := s.send(ctx, []byte(`{"type":"reset"}`)); err != nil {
					return err
				}
				subscribed = false
			case err != nil:
				return fmt.Errorf("get changes: %w", err)
			default:
				if !changes.Empty || !answered {
					if err := s.send(ctx, changes.Data); err != nil {
						return err
					}
				}
				since, more, answered = changes.Revision, changes.More, true
			}
		}
		if more {
			changed = closedChan
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case since = <-s.subscribe:
			subscribed, answered = true, false
		case <-changed:
		}
	}
}

//nolint:gochecknoglobals
var closedChan = func() <-chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

func (s *librarySocket) keepAlive(ctx context.Context, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}

		if err := s.checkUser(); err != nil {
			return err
		}
		// browsers don't let a page see pings, so there is a message too
		if err := s.send(ctx, []byte(`{"type":"alive"}`)); err != nil {
			return err
		}
		if err := s.ping(ctx); err != nil {
			return err
		}
	}
}

// checkUser gets the user again, who may have changed the password or linked Last.fm since
func (s *librarySocket) checkUser() error {
	old := s.user.Load()
	user, err := s.userCache.GetUserByName(old.Name)
	if err != nil {
		log.Printf("error getting user for library socket: %v", err)
		return nil // the password is most likely still right
	}
	if user == nil || user.ID != old.ID || user.Password != old.Password {
		// before returning, as that cuts the connection
		_ = s.conn.Close(websocket.StatusPolicyViolation, errSocketUser.Error())
		return errSocketUser
	}
	s.user.Store(user)
	return nil
}

func (s *librarySocket) ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, socketTimeout)
	defer cancel()
	return s.conn.Ping(ctx)
}

type socketMessage struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Since  string `json:"since"`
	Item   string `json:"item"`
	Rating *int   `json:"rating"`
	Time   int64  `json:"time"` // unix, in ms
}

type socketDone struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type socketFailed struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Retry   bool   `json:"retry"`
}

func (s *librarySocket) receive(ctx context.Context) error {
	for {
		_, data, err := s.conn.Read(ctx)
		if err != nil {
			return err
		}
		var msg socketMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			if err := s.fail(ctx, msg.ID, fmt.Errorf("%w: %w", library.ErrInvalid, err)); err != nil {
				return err
			}
			continue
		}

		if msg.Type == "subscribe" {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case s.subscribe <- msg.Since:
			}
			continue
		}

		if err := s.checkUser(); err != nil {
			return err
		}
		if err := s.do(ctx, msg); err != nil {
			err = s.fail(ctx, msg.ID, err)
		} else {
			err = s.sendJSON(ctx, socketDone{"done", msg.ID})
		}
		if err != nil {
			return err
		}
	}
}

func (s *librarySocket) do(ctx context.Context, msg socketMessage) error {
	item, err := specid.New(msg.Item)
	if err != nil {
		return fmt.Errorf("%w: item: %w", library.ErrInvalid, err)
	}
	action := library.Action{Type: msg.Type, Item: item}
	if msg.Rating != nil {
		action.Rating = *msg.Rating
	} else if msg.Type == library.ActionRate {
		return fmt.Errorf("%w: no rating", library.ErrInvalid) // rather than removing it
	}
	if msg.Time != 0 {
		action.Time = time.UnixMilli(msg.Time)
	}
	return s.library.Do(ctx, s.user.Load(), msg.ID, action)
}

func (s *librarySocket) fail(ctx context.Context, id string, err error) error {
	msg := socketFailed{Type: "failed", ID: id, Message: err.Error()}
	switch {
	case errors.Is(err, library.ErrInvalid):
		msg.Code = "invalid"
	case errors.Is(err, library.ErrNotFound):
		msg.Code = "notFound"
	default:
		msg.Code, msg.Retry = "error", true
		log.Printf("error in library socket: %v", err)
	}
	return s.sendJSON(ctx, msg)
}

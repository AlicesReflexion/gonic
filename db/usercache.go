package db

import (
	"sync"
	"time"
)

// UserCache is a short lived, in memory cache of users by name. it saves a database
// round trip on every authenticated request.
type UserCache struct {
	dbc *DB
	ttl time.Duration

	mu    sync.Mutex
	gen   uint64 // bumped by Invalidate so in flight lookups don't store stale users
	users map[string]userCacheEntry
}

type userCacheEntry struct {
	user    User
	expires time.Time
}

const userCacheMaxEntries = 256

func NewUserCache(dbc *DB, ttl time.Duration) *UserCache {
	return &UserCache{
		dbc:   dbc,
		ttl:   ttl,
		users: map[string]userCacheEntry{},
	}
}

// GetUserByName returns a copy of the user with the given name, or nil if no user matches.
// misses and errors are never cached, so new users can authenticate immediately.
func (c *UserCache) GetUserByName(name string) (*User, error) {
	now := time.Now()
	c.mu.Lock()
	entry, ok := c.users[name]
	gen := c.gen
	c.mu.Unlock()
	if ok && now.Before(entry.expires) {
		user := entry.user
		return &user, nil
	}

	user, err := c.dbc.GetUserByName(name)
	if err != nil || user == nil {
		return user, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if gen != c.gen {
		return user, nil
	}
	if len(c.users) >= userCacheMaxEntries {
		for k, e := range c.users {
			if !now.Before(e.expires) {
				delete(c.users, k)
			}
		}
		if len(c.users) >= userCacheMaxEntries {
			clear(c.users)
		}
	}
	c.users[name] = userCacheEntry{user: *user, expires: now.Add(c.ttl)}
	return user, nil
}

// Invalidate drops every cached user. call it after any user is created, changed, or deleted.
// a nil *UserCache is a no-op.
func (c *UserCache) Invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.gen++
	clear(c.users)
	c.mu.Unlock()
}

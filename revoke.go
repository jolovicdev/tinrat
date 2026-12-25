package main

import (
	"net/http"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

const revokedKey = "m/revoked/"

// logins knows who is connected and whose tokens have ended early.
type logins struct {
	mu      sync.RWMutex
	conns   map[string]map[*conn]bool // by user
	revoked map[string]time.Time      // by user: tokens that expire by then have ended already
}

func (l *logins) expired(t Token) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.ended(t)
}

func (l *logins) ended(t Token) bool {
	return !time.Now().Before(t.Expires) || !t.Expires.After(l.revoked[t.User])
}

// add gives the connection its token, unless that has ended. It sets the timer under the lock,
// so that it can't undo what revoke does to it.
func (l *logins) add(c *conn, t Token) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended(t) {
		return false
	}
	if l.conns[t.User] == nil {
		l.conns[t.User] = map[*conn]bool{}
	}
	l.conns[t.User][c] = true
	c.token = t
	c.expiry.Reset(time.Until(t.Expires))
	return true
}

func (l *logins) remove(c *conn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.conns[c.token.User], c)
	if len(l.conns[c.token.User]) == 0 {
		delete(l.conns, c.token.User)
	}
}

// revoke ends the user's tokens that expire by the given time, and returns once that is on disk.
func (db *DB) revoke(user string, until time.Time) {
	saved := make(chan struct{})
	db.requests <- request{
		do: func() error {
			db.logins.mu.Lock()
			defer db.logins.mu.Unlock()
			if !until.After(db.logins.revoked[user]) {
				return nil // or tokens that ended would work again
			}
			db.logins.revoked[user] = until
			for c := range db.logins.conns[user] {
				if db.logins.ended(c.token) {
					c.expiry.Reset(0)
				}
			}
			return db.batch.Set([]byte(revokedKey+user), []byte(until.Format(time.RFC3339Nano)), nil)
		},
		done: func(uint64, error) { close(saved) },
	}
	<-saved
}

// loadRevoked also deletes what is out of date.
func (db *DB) loadRevoked() error {
	keys, err := db.pebble.NewIter(&pebble.IterOptions{LowerBound: []byte(revokedKey), UpperBound: []byte(after(revokedKey))})
	if err != nil {
		return err
	}
	defer keys.Close()
	for ok := keys.First(); ok; ok = keys.Next() {
		until, err := time.Parse(time.RFC3339Nano, string(keys.Value()))
		if err != nil {
			return err
		}
		if time.Now().After(until) {
			db.batch.Delete(keys.Key(), nil)
			continue
		}
		db.logins.revoked[string(keys.Key()[len(revokedKey):])] = until
	}
	return keys.Error()
}

func (db *DB) answerRevoke(w http.ResponseWriter, r *http.Request) {
	// Without this, any website could send it from the browser of somebody who can reach the address.
	if err := http.NewCrossOriginProtection().Check(r); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	user := r.FormValue("user")
	until, err := time.Parse(time.RFC3339, r.FormValue("until"))
	if r.Method != http.MethodPost || user == "" || err != nil {
		http.Error(w, "POST a user and until, a time like 2030-01-31T12:00:00Z", http.StatusBadRequest)
		return
	}
	db.revoke(user, until)
	say(user, "revoke", "until ", until.Format(time.RFC3339))
	w.Write([]byte("ok\n"))
}

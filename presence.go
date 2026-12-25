package main

import (
	"bytes"
	"errors"
	"maps"
	"net/url"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

var grace = 10 * time.Second // how long a session outlives its last connection

var errCut = errors.New("the session moved to another connection")

type session struct {
	link *link // its newest connection, which may be gone
	// set holds every field it set with whileConnected, even if somebody took the field away since.
	set map[string]place
}

// link ties a connection to its session. A client that comes back sends its unanswered saves again,
// so its old connection is cut: a save still on its way there must not land on top of newer ones.
type link struct {
	session string
	cut     bool
}

// newLink puts the user in the session's name, so nobody can take over the session of another user.
func newLink(user, session string) *link {
	return &link{session: url.QueryEscape(user) + ":" + session}
}

func (db *DB) connect(l *link) {
	s := db.sessions[l.session]
	if s == nil {
		s = &session{set: map[string]place{}}
		db.sessions[l.session] = s
	}
	if s.link != nil {
		s.link.cut = true
	}
	s.link = l
}

func (db *DB) disconnect(l *link) {
	time.AfterFunc(grace, func() {
		db.requests <- request{do: func() error {
			if cur := db.sessions[l.session]; cur != nil && cur.link == l {
				db.endSession(l.session)
			}
			return nil
		}}
	})
}

func (db *DB) canHold(l *link, p place) bool {
	set := db.sessions[l.session].set
	if _, ok := set[p.path()]; ok || len(set) < maxHolds {
		return true
	}
	// Make room by forgetting what others took away.
	maps.DeleteFunc(set, func(_ string, p place) bool { return !db.owners[p.cardPath()][p.field][l.session] })
	return len(set) < maxHolds
}

func (db *DB) own(l *link, p place) {
	db.sessions[l.session].set[p.path()] = p
	db.addOwner(p, l.session)
	db.batch.Set([]byte("o"+p.path()+"/"+l.session), nil, nil)
}

func (db *DB) addOwner(p place, session string) {
	fields := db.owners[p.cardPath()]
	if fields == nil {
		fields = map[string]map[string]bool{}
		db.owners[p.cardPath()] = fields
	}
	if fields[p.field] == nil {
		fields[p.field] = map[string]bool{}
	}
	fields[p.field][session] = true
}

func (db *DB) release(cardPath, field, session string) {
	fields := db.owners[cardPath]
	if !fields[field][session] {
		return
	}
	db.batch.Delete([]byte("o"+cardPath+"/"+field+"/"+session), nil)
	if delete(fields[field], session); len(fields[field]) == 0 {
		delete(fields, field)
	}
	if len(fields) == 0 {
		delete(db.owners, cardPath)
	}
}

// disown ends every session's hold on the path and what is below it.
// The session that asked for it (l, if it has one) won't try to restore them, so it can forget them.
func (db *DB) disown(l *link, p place) {
	if l != nil {
		base := p.path()
		prefix := base + "/"
		maps.DeleteFunc(db.sessions[l.session].set, func(path string, _ place) bool {
			return path == base || strings.HasPrefix(path, prefix)
		})
	}
	db.releaseBelow(p)
}

func (db *DB) releaseBelow(p place) {
	if p.card == "" {
		for path := range db.owners {
			if card, ok := strings.CutPrefix(path, p.dir+"/"); ok {
				db.releaseBelow(place{p.folder, p.dir, card, ""})
			}
		}
		return
	}
	cardPath := p.cardPath()
	for field, sessions := range db.owners[cardPath] {
		if coversField(p.field, field) {
			for session := range sessions {
				db.release(cardPath, field, session)
			}
		}
	}
}

func coversField(root, field string) bool {
	return root == "" || field == root || strings.HasPrefix(field, root+"/")
}

// owned reports whether a session owns the field or something above it. "" stands for any session.
func (db *DB) owned(p place, field, session string) bool {
	fields := db.owners[p.cardPath()]
	for ; field != ""; field = parent(field) {
		if fields[field][session] || session == "" && len(fields[field]) > 0 {
			return true
		}
	}
	return false
}

// restore gives a returning session its field back. It does nothing if the session never ended, or if
// a value that no session owns is in the way. What another session owns stays, and gets one more owner.
func (db *DB) restore(l *link, p place, e edit) error {
	set := db.sessions[l.session].set
	if _, ok := set[p.path()]; ok {
		return nil
	}
	others := edit{}
	for field, v := range db.load(p).new {
		if !coversField(p.field, field) && !strings.HasPrefix(p.field, field+"/") {
			continue
		}
		if !db.owned(p, field, "") {
			set[p.path()] = p // so that it isn't tried again after a short absence
			return nil
		}
		if !db.owned(p, field, l.session) {
			others[field] = v
		}
	}
	if len(others) == 0 || !db.owned(p, p.field, "") {
		if err := db.save(p, e, others); err != nil {
			return err
		}
	}
	db.own(l, p)
	return nil
}

func (db *DB) endSession(name string) {
	gone := map[place]edit{} // by card
	for _, p := range db.sessions[name].set {
		cardPath := p.cardPath()
		if !db.owners[cardPath][p.field][name] {
			continue
		}
		db.release(cardPath, p.field, name)
		c := place{p.folder, p.dir, p.card, ""}
		if gone[c] == nil {
			gone[c] = edit{}
		}
		gone[c][p.field] = ""
	}
	for p, e := range gone {
		ch := db.load(p)
		orig := ch.new
		var next card
		for field := range orig {
			if e.covers(field) && !db.owned(p, field, "") {
				if next == nil {
					next = maps.Clone(orig)
				}
				delete(next, field)
			}
		}
		if next != nil {
			ch.new = next
		}
	}
	delete(db.sessions, name)
}

// dropSessions ends every session a previous run left behind.
func (db *DB) dropSessions() error {
	keys, err := db.pebble.NewIter(&pebble.IterOptions{LowerBound: []byte("o/"), UpperBound: []byte("o0")})
	if err != nil {
		return err
	}
	defer keys.Close()
	for ok := keys.First(); ok; ok = keys.Next() {
		i := bytes.LastIndexByte(keys.Key(), '/')
		path, name := string(keys.Key()[1:i]), string(keys.Key()[i+1:])
		p, err := db.place(path)
		if err != nil || p.field == "" {
			// The folder left the schema, so there is no card to change.
			db.batch.Delete(keys.Key(), nil)
			db.batch.Delete([]byte("d"+path), nil)
			db.deletePrefix("d" + path + "/")
			continue
		}
		if db.sessions[name] == nil {
			db.sessions[name] = &session{set: map[string]place{}}
		}
		db.sessions[name].set[path] = p
		db.addOwner(p, name)
	}
	for name := range db.sessions {
		db.endSession(name)
	}
	return keys.Error()
}

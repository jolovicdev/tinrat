package main

import (
	"maps"
	"sync"

	"github.com/cockroachdb/pebble/v2"
)

const (
	maxWatches = 1000  // for one client
	maxOutbox  = 10000 // cards one watch may have waiting
	maxReplies = 1000
	maxSaves   = 100 // that one client has with the writer at a time
	maxSaving  = 4 * maxCard
)

type message struct {
	ID        int64           `json:"id"`
	OK        bool            `json:"ok,omitzero"`
	Rev       uint64          `json:"rev,omitzero"`
	User      string          `json:"user,omitzero"`      // whom the token is for
	Card      bool            `json:"card,omitzero"`      // the save replaced a whole card, so held fields stayed
	ExpiresIn int64           `json:"expiresIn,omitzero"` // milliseconds until the token does
	Result    map[string]card `json:"result,omitzero"`
	Cards     map[string]card `json:"cards,omitzero"`
	Gone      []string        `json:"gone,omitzero"`
	Value     *value          `json:"value,omitzero"` // takes the place of result, cards and gone for one card or field
	Again     bool            `json:"again,omitzero"`
	Error     string          `json:"error,omitzero"`
}

// live is one query that any number of clients watch.
// The writer leaves news in it and moves on. Its own goroutine passes the news to the watches.
type live struct {
	query
	watches int // the writer's count
	wake    chan struct{}

	mu           sync.Mutex
	rev          uint64
	cards        map[string]card
	joined, left []*watch
	ended        bool
}

func (l *live) tell(f func()) {
	l.mu.Lock()
	f()
	l.mu.Unlock()
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *live) run(db *DB) {
	watches := map[*watch]bool{}
	for range l.wake {
		l.mu.Lock()
		rev, cards, joined, left, ended := l.rev, l.cards, l.joined, l.left, l.ended
		l.cards, l.joined, l.left = nil, nil, nil
		l.mu.Unlock()
		for _, w := range joined {
			watches[w] = true
		}
		for _, w := range left {
			delete(watches, w)
		}
		if ended {
			for w := range watches {
				w.end(message{ID: w.id, Again: true})
			}
			return
		}
		if len(cards) > 0 {
			for w := range watches {
				if !w.push(rev, cards) {
					delete(watches, w)
					db.unwatch(w)
				}
			}
		}
	}
}

// notify works backwards from each changed card to the live queries it matters to.
func (db *DB) notify() {
	if len(db.lives) == 0 {
		return
	}
	news := map[*live]map[string]card{}
	for _, ch := range db.changes {
		tell := func(group, key string, c card) {
			for s, l := range db.lives[group] {
				if l.index != nil && (key < s.lo || key >= s.hi) {
					continue
				}
				if news[l] == nil {
					news[l] = map[string]card{}
				}
				news[l][ch.card] = c
			}
		}
		tell("d"+ch.dir+"/", "", ch.new)
		tell("d"+ch.cardPath()+"/", "", ch.new)
		for group := range ch.fieldGroups() {
			tell(group, "", ch.new)
		}
		for _, x := range ch.indexes {
			// Old matches go first, so a card that still matches ends up as sent, not gone.
			was, start, stop := x.key(ch.dir, ch.card, ch.old)
			tell(was[:start], was, nil)
			tell(was[:stop], was, nil)
			is, start, stop := x.key(ch.dir, ch.card, ch.new)
			tell(is[:start], is, ch.new)
			tell(is[:stop], is, ch.new)
		}
	}
	for l, cards := range news {
		l.tell(func() {
			if l.cards == nil {
				l.cards = map[string]card{}
			}
			maps.Copy(l.cards, cards)
			l.rev = db.rev
		})
	}
}

// fieldGroups returns the group of every changed field and of the objects around it.
func (ch *change) fieldGroups() map[string]bool {
	groups := map[string]bool{}
	for _, c := range []card{ch.old, ch.new} {
		for field := range c {
			if ch.old[field] == ch.new[field] {
				continue
			}
			for ; field != ""; field = parent(field) {
				groups["d"+ch.cardPath()+"/"+field+"/"] = true
			}
		}
	}
	return groups
}

// watch is one client's view of a live query. Its outbox's lock guards the fields after out.
type watch struct {
	query
	id  int64
	out *outbox

	live    *live // the writer's
	since   uint64
	started bool
	over    bool
	queued  bool
	rev     uint64
	cards   map[string]card // newest version of each card not sent yet
	size    int             // bytes in cards
}

// watch sends the first result itself. Changes made meanwhile wait in the watch.
func (db *DB) watch(w *watch) error {
	var snapshot *pebble.Snapshot
	registered := make(chan struct{})
	db.requests <- request{done: func(rev uint64, _ error) {
		l := db.lives[w.group][w.span]
		if l == nil {
			l = &live{query: w.query, wake: make(chan struct{}, 1)}
			if db.lives[w.group] == nil {
				db.lives[w.group] = map[span]*live{}
			}
			db.lives[w.group][w.span] = l
			go l.run(db)
		}
		l.watches++
		w.live = l
		w.since = rev
		l.tell(func() { l.joined = append(l.joined, w) })
		snapshot = db.pebble.NewSnapshot()
		close(registered)
	}}
	<-registered
	db.reading <- struct{}{}
	cards, err := w.read(snapshot)
	<-db.reading
	snapshot.Close()
	if err != nil {
		db.unwatch(w)
		return err
	}
	w.start(w.result(w.id, w.since, cards))
	return nil
}

func (db *DB) unwatch(w *watch) {
	w.out.mu.Lock()
	w.over = true
	w.clear()
	w.out.mu.Unlock()
	db.requests <- request{done: func(uint64, error) {
		l := w.live
		if l == nil {
			return
		}
		w.live = nil
		l.tell(func() { l.left = append(l.left, w) })
		if l.watches--; l.watches == 0 {
			db.forget(l)
		}
	}}
}

func (db *DB) forget(l *live) {
	if db.lives[l.group][l.span] == l {
		delete(db.lives[l.group], l.span)
		if len(db.lives[l.group]) == 0 {
			delete(db.lives, l.group)
		}
	}
	l.tell(func() { l.ended = true })
}

func (db *DB) endWatches(dir string) {
	for _, group := range db.lives {
		for _, l := range group {
			if l.dir == dir {
				db.forget(l)
			}
		}
	}
}

func (q query) result(id int64, rev uint64, cards map[string]card) message {
	if q.card == "" {
		return message{ID: id, Rev: rev, Result: cards}
	}
	return message{ID: id, Rev: rev, Value: q.value(cards)}
}

func (w *watch) start(first message) {
	w.out.mu.Lock()
	defer w.out.mu.Unlock()
	if w.over {
		return
	}
	w.out.add(first)
	w.started = true
	w.queue()
}

// push returns false once the watch is over.
func (w *watch) push(rev uint64, cards map[string]card) bool {
	w.out.mu.Lock()
	defer w.out.mu.Unlock()
	if w.over {
		return false
	}
	if rev <= w.since {
		return true
	}
	if w.cards == nil {
		w.cards = map[string]card{}
	}
	for name, c := range cards {
		if w.field != "" {
			c = c.part(w.field)
		}
		size := len(name) + c.size()
		if old, ok := w.cards[name]; ok {
			size -= len(name) + old.size()
		}
		w.cards[name] = c
		w.size += size
		w.out.waiting += size
	}
	w.rev = rev
	if len(w.cards) > maxOutbox || w.out.waiting > maxRead {
		w.finish(message{ID: w.id, Again: true})
		return false
	}
	w.queue()
	return true
}

func (w *watch) queue() {
	if w.started && !w.queued && len(w.cards) > 0 {
		w.queued = true
		w.out.news = append(w.out.news, w)
	}
	w.out.changed.Broadcast()
}

// end stops the watch and tells the client why.
func (w *watch) end(last message) {
	w.out.mu.Lock()
	defer w.out.mu.Unlock()
	if !w.over {
		w.finish(last)
	}
}

func (w *watch) finish(last message) {
	w.over = true
	w.clear()
	w.out.add(last)
	w.out.changed.Broadcast()
}

func (w *watch) clear() {
	w.out.waiting -= w.size
	w.cards, w.size = nil, 0
}

func (w *watch) news() message {
	m := message{ID: w.id, Rev: w.rev}
	if w.card != "" {
		m.Value = w.value(w.cards)
		return m
	}
	for name, c := range w.cards {
		if len(c) == 0 {
			m.Gone = append(m.Gone, name)
			continue
		}
		if m.Cards == nil {
			m.Cards = map[string]card{}
		}
		m.Cards[name] = c
	}
	return m
}

// outbox holds what one client hasn't been sent yet.
type outbox struct {
	mu      sync.Mutex
	changed *sync.Cond
	replies []message
	size    int // bytes in replies
	news    []*watch
	waiting int // bytes of cards in the watches
	saves   int // that the writer still has to answer
	saving  int // bytes in those
	closed  bool
}

func newOutbox() *outbox {
	o := &outbox{}
	o.changed = sync.NewCond(&o.mu)
	return o
}

func (o *outbox) add(m message) {
	o.replies = append(o.replies, m)
	o.size += len(m.Error)
	if m.Value != nil {
		o.size += m.Value.size()
	}
	for _, c := range m.Result {
		o.size += c.size()
	}
}

func (o *outbox) reply(m message) {
	o.mu.Lock()
	o.add(m)
	o.mu.Unlock()
	o.changed.Broadcast()
}

// take waits for something to send. It returns false once the outbox is closed.
func (o *outbox) take() ([]message, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for len(o.replies) == 0 && len(o.news) == 0 && !o.closed {
		o.changed.Wait()
	}
	if o.closed {
		return nil, false
	}
	all := o.replies
	for _, w := range o.news {
		w.queued = false
		if !w.over {
			all = append(all, w.news())
			w.clear()
		}
	}
	o.replies, o.size, o.news = nil, 0, nil
	o.changed.Broadcast()
	return all, true
}

// waitForRoom blocks a client that sends requests faster than it reads the replies,
// or faster than its saves get done, because the others have to save too.
func (o *outbox) waitForRoom() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for !o.closed && (len(o.replies) >= maxReplies || o.size >= maxRead ||
		o.saves >= maxSaves || o.saving >= maxSaving) {
		o.changed.Wait()
	}
}

func (o *outbox) countSave(saves, bytes int) {
	o.mu.Lock()
	o.saves += saves
	o.saving += bytes
	o.mu.Unlock()
	o.changed.Broadcast()
}

func (o *outbox) close() {
	o.mu.Lock()
	o.closed = true
	o.mu.Unlock()
	o.changed.Broadcast()
}

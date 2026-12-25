package main

import (
	"maps"
	"strconv"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

const (
	maxBatch  = 1000
	maxCached = 64 << 20
)

type DB struct {
	pebble   *pebble.DB
	folders  []*folder
	requests chan request
	reading  chan struct{} // limits how many queries run at once
	logins   logins

	// Everything below belongs to the writer.
	rev      uint64
	batch    *pebble.Batch
	changes  map[string]*change // by card path
	waiting  []request
	cards    map[string]card // recently used, by card path
	cached   int             // bytes in cards
	lives    map[string]map[liveKey]*live
	sessions map[string]*session
	owners   map[string]map[string]map[string]bool // sessions that own a field, by card path and field
}

type change struct {
	place
	old, new card
}

// request is work for the writer. do and done both run on its goroutine.
type request struct {
	do    func() error
	done  func(rev uint64, err error) // runs once the change is on disk
	alone bool                        // gets its own batch
	from  *link                       // nil if the client has no session
	err   error
}

func Open(dir string, schema Schema) (*DB, error) {
	folders, err := schema.folders()
	if err != nil {
		return nil, err
	}
	p, err := pebble.Open(dir, &pebble.Options{
		FormatMajorVersion: pebble.FormatNewest,
		Logger:             pebbleLog{},
		EventListener:      &pebble.EventListener{BackgroundError: die},
	})
	if err != nil {
		return nil, err
	}
	db := &DB{
		pebble:   p,
		folders:  folders,
		requests: make(chan request, maxBatch),
		reading:  make(chan struct{}, 64),
		logins:   logins{conns: map[string]map[*conn]bool{}, revoked: map[string]time.Time{}},
		batch:    p.NewBatch(),
		changes:  map[string]*change{},
		cards:    map[string]card{},
		lives:    map[string]map[liveKey]*live{},
		sessions: map[string]*session{},
		owners:   map[string]map[string]map[string]bool{},
	}
	if db.rev, err = revision(p); err != nil {
		return nil, err
	}
	if err := db.numberIndexes(); err != nil {
		return nil, err
	}
	if err := db.dropSessions(); err != nil {
		return nil, err
	}
	if err := db.loadRevoked(); err != nil {
		return nil, err
	}
	db.flush()
	type unfinished struct {
		folder *folder
		index  *index
		from   string
	}
	var ready []*index
	var rest []unfinished
	for _, f := range folders {
		for _, x := range f.indexes {
			if x.ready.Load() {
				continue
			}
			// The first step runs here, so a small database opens with every index ready.
			if from := db.build(f, x, ""); from == "" {
				ready = append(ready, x)
			} else {
				rest = append(rest, unfinished{f, x, from})
			}
		}
	}
	if len(ready) > 0 {
		db.recordIndexes(ready...)
	}
	db.flush()
	for _, x := range ready {
		x.ready.Store(true)
	}
	go db.run()
	for _, u := range rest {
		go db.buildRest(u.folder, u.index, u.from)
	}
	return db, nil
}

func (db *DB) run() {
	for first := range db.requests {
		db.start(first)
		for n := 1; n < maxBatch && len(db.changes) < maxBatch && len(db.requests) > 0; n++ {
			db.start(<-db.requests)
		}
		db.flush()
	}
}

func (db *DB) start(r request) {
	if r.alone {
		db.flush()
	}
	if r.from != nil && r.from.cut {
		r.err = errCut
	} else if r.do != nil {
		r.err = r.do()
	}
	db.waiting = append(db.waiting, r)
	if r.alone {
		db.flush()
	}
}

// flush commits the batch, tells the live queries and then answers the requests.
func (db *DB) flush() {
	for path, ch := range db.changes {
		if maps.Equal(ch.old, ch.new) {
			delete(db.changes, path)
			continue
		}
		db.write(ch)
	}
	if !db.batch.Empty() {
		db.rev++
		db.batch.Set([]byte("m/revision"), strconv.AppendUint(nil, db.rev, 10), nil)
		if err := db.batch.Commit(pebble.Sync); err != nil {
			die(err) // memory and disk may disagree
		}
		db.batch = db.pebble.NewBatch()
		db.remember()
		db.notify()
	}
	clear(db.changes)
	if db.cached > maxCached {
		clear(db.cards)
		db.cached = 0
	}
	for _, r := range db.waiting {
		if r.done != nil {
			r.done(db.rev, r.err)
		}
	}
	db.waiting = nil
}

func (db *DB) write(ch *change) {
	path := "d" + ch.cardPath() + "/"
	for field := range ch.old {
		if _, ok := ch.new[field]; !ok {
			db.batch.Delete([]byte(path+field), nil)
		}
	}
	for field, v := range ch.new {
		if v != ch.old[field] {
			db.batch.Set([]byte(path+field), []byte(v), nil)
		}
	}
	for _, x := range ch.indexes {
		was, _, _ := x.key(ch.dir, ch.card, ch.old)
		is, _, _ := x.key(ch.dir, ch.card, ch.new)
		if was == is {
			continue
		}
		if was != "" {
			db.batch.Delete([]byte(was), nil)
		}
		if is != "" {
			db.batch.Set([]byte(is), nil, nil)
		}
	}
}

func (db *DB) load(p place) *change {
	path := p.cardPath()
	ch := db.changes[path]
	if ch == nil {
		c, ok := db.cards[path]
		settled := c
		if !ok {
			data, err := db.pebble.NewIter(nil)
			if err != nil {
				die(err)
			}
			if c, err = readFields(data, path, "d"+path+"/"); err != nil {
				die(err)
			}
			data.Close()
			settled = maps.Clone(c)
			settled.settle()
			db.cards[path] = c
			db.cached += len(path) + c.size()
		}
		ch = &change{p, c, settled} // what settle removed goes from the disk too
		db.changes[path] = ch
	}
	return ch
}

func (db *DB) remember() {
	for path, ch := range db.changes {
		db.cards[path] = ch.new
		db.cached += ch.new.size() - ch.old.size()
	}
}

// save applies edits to one card.
func (db *DB) save(p place, edits ...edit) error {
	ch := db.load(p)
	next := maps.Clone(ch.new)
	for _, e := range edits {
		next.apply(e)
	}
	if next.size() > maxCard {
		return errCardSize
	}
	ch.new = next
	return nil
}

// replace swaps the whole card, except for fields that a session owns.
func (db *DB) replace(p place, e edit) error {
	ch := db.load(p)
	next := card{}
	for field, v := range e {
		if v != "" && !db.owned(p, field, "") {
			next[field] = v
		}
	}
	owned := edit{}
	for field, v := range ch.new {
		if db.owned(p, field, "") {
			owned[field] = v
		}
	}
	next.apply(owned)
	if next.size() > maxCard {
		return errCardSize
	}
	ch.new = next
	return nil
}

// deleteFolder has to run alone, because it skips the changes in the batch.
func (db *DB) deleteFolder(p place) {
	db.deletePrefix("d" + p.dir + "/")
	for _, x := range p.indexes {
		db.deletePrefix(x.prefix(p.dir))
	}
	clear(db.cards)
	db.cached = 0
	db.endWatches(p.dir)
}

func (db *DB) deletePrefix(prefix string) {
	db.batch.DeleteRange([]byte(prefix), []byte(after(prefix)), nil)
}

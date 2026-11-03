package main

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

const (
	buildStep  = 1000
	maxIndexed = 6*maxPath + 2 // no JSON for text of maxPath bytes is longer, so don't bother to read it
)

type index struct {
	number int
	fields []string
	ready  atomic.Bool // every card is in
}

func (x *index) prefix(dir string) string {
	return "i/" + strconv.Itoa(x.number) + dir + "/"
}

// key returns where a card sits in the index, and where its last value starts and stops.
// A card without all of the fields isn't in the index and gets "".
func (x *index) key(dir, name string, c card) (key string, start, stop int) {
	key = x.prefix(dir)
	for _, field := range x.fields {
		text := c[field]
		if len(text) > maxIndexed {
			return "", 0, 0
		}
		v, ok := encode(decode(text))
		if !ok {
			return "", 0, 0
		}
		start = len(key)
		key += v
	}
	return key + name, start, len(key)
}

// name returns the card at the end of an index key.
func (x *index) name(dir, key string) string {
	rest := key[len(x.prefix(dir)):]
	for range x.fields {
		rest = rest[encodedLen(rest):]
	}
	return rest
}

type indexRecord struct {
	Folder string   `json:"folder"`
	Fields []string `json:"fields"`
	Number int      `json:"number"`
	Ready  bool     `json:"ready"`
}

// numberIndexes gives every index in the schema its number and deletes indexes the schema dropped.
func (db *DB) numberIndexes() error {
	text, err := get(db.pebble, "m/indexes")
	if err != nil {
		return err
	}
	var records []indexRecord
	if text != "" {
		if err := json.Unmarshal([]byte(text), &records); err != nil {
			return err
		}
	}
	last := 0
	for _, r := range records {
		last = max(last, r.Number)
		x := db.recorded(r)
		if x == nil {
			db.deletePrefix("i/" + strconv.Itoa(r.Number) + "/")
			continue
		}
		x.number = r.Number
		x.ready.Store(r.Ready)
	}
	for _, f := range db.folders {
		for _, x := range f.indexes {
			if x.number == 0 {
				last++
				x.number = last
			}
		}
	}
	db.recordIndexes()
	return nil
}

func (db *DB) recorded(r indexRecord) *index {
	for _, f := range db.folders {
		for _, x := range f.indexes {
			if f.pattern == r.Folder && slices.Equal(x.fields, r.Fields) {
				return x
			}
		}
	}
	return nil
}

func (db *DB) recordIndexes() {
	records := []indexRecord{}
	for _, f := range db.folders {
		for _, x := range f.indexes {
			records = append(records, indexRecord{f.pattern, x.fields, x.number, x.ready.Load()})
		}
	}
	text, err := json.Marshal(records)
	if err != nil {
		die(err)
	}
	db.batch.Set([]byte("m/indexes"), text, nil)
}

// build adds the next cards to the index, from a key on. It returns the key to go on from, or "" at the end.
func (db *DB) build(f *folder, x *index, from string) string {
	fixed, _, _ := strings.Cut("d"+f.pattern+"/", "*")
	data, err := db.pebble.NewIter(&pebble.IterOptions{LowerBound: []byte(fixed), UpperBound: []byte(after(fixed))})
	if err != nil {
		die(err)
	}
	defer data.Close()
	data.SeekGE([]byte(from))
	for n := 0; data.Valid(); n++ {
		if n == buildStep {
			return string(data.Key())
		}
		p, err := db.place(string(data.Key()[1:]))
		if err != nil || p.folder != f || p.field == "" {
			data.Next()
			continue
		}
		c, err := readCard(data, p.cardPath())
		if err != nil {
			die(err)
		}
		if key, _, _ := x.key(p.dir, p.card, c); key != "" {
			db.batch.Set([]byte(key), nil, nil)
		}
	}
	if err := data.Error(); err != nil {
		die(err)
	}
	return ""
}

// finish opens the index to queries. Once the server runs, its keys must be committed already.
func (db *DB) finish(x *index) {
	x.ready.Store(true)
	db.recordIndexes()
}

func (db *DB) buildRest(f *folder, x *index, from string) {
	name := f.pattern + " by " + strings.Join(x.fields, ", ")
	say("tinrat", "index", name, " is being built")
	began := time.Now()
	built := make(chan struct{}, 1)
	step := func(do func()) {
		db.requests <- request{
			alone: true,
			do:    func() error { do(); return nil },
			done:  func(uint64, error) { built <- struct{}{} },
		}
		<-built
	}
	for from != "" {
		step(func() { from = db.build(f, x, from) })
	}
	step(func() { db.finish(x) })
	say("tinrat", "index", name, " is ready after ", time.Since(began).Round(time.Millisecond))
}

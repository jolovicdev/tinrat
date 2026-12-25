package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

const maxRead = 16 << 20

// Filter picks cards from a folder: any number of ==, then one range or sort.
type Filter struct {
	Where [][3]any
	Sort  string
	Desc  bool
	Limit int
}

// query is a range of keys. A card matches when its key is in the range.
type query struct {
	place
	span
	index *index // nil reads the d keys
	group string // the part of the key every match shares
	desc  bool
	limit int

	filter *Filter // as the client asked, not a copy because queries are passed by value
}

type span struct{ lo, hi string }

func (p place) query(f Filter) (query, error) {
	q := query{place: p, filter: &f, desc: f.Desc, limit: f.Limit}
	if f.Limit < 0 {
		return q, errors.New("limit can't be negative")
	}
	if p.card != "" {
		if len(f.Where) > 0 || f.Sort != "" || f.Limit > 0 {
			return q, fmt.Errorf("%s is one card, only folders can be filtered", p.cardPath())
		}
		q.group = "d" + p.cardPath() + "/"
		if p.field != "" {
			q.group += p.field + "/"
		}
		return q, nil
	}
	if len(f.Where) == 0 && f.Sort == "" {
		q.group = "d" + p.dir + "/"
		q.lo, q.hi = q.group, after(q.group)
		return q, nil
	}

	var fields []string
	var equal []byte
	var ranged string // the field after the ==, if there is one
	for _, w := range f.Where {
		field, _ := w[0].(string)
		op, _ := w[1].(string)
		v, ok := encode(w[2])
		if !ok {
			return q, fmt.Errorf("can't compare %s with a list, an object, null or long text", field)
		}
		if op == "==" {
			if ranged != "" {
				return q, errors.New("put every == before the range")
			}
			fields = append(fields, field)
			equal = append(equal, v...)
			continue
		}
		if ranged != "" && ranged != field {
			return q, errors.New("only one field can have a range")
		}
		ranged = field
		// A range only holds values of its own type. Both bools count as one type.
		lo, hi := v[:1], after(v[:1])
		if v[0] <= 2 {
			lo, hi = "\x01", "\x03"
		}
		switch op {
		case ">":
			lo = after(v)
		case ">=":
			lo = v
		case "<":
			hi = v
		case "<=":
			hi = after(v)
		default:
			return q, fmt.Errorf("unknown comparison %q", op)
		}
		q.lo = max(q.lo, lo)
		if q.hi == "" || hi < q.hi {
			q.hi = hi
		}
	}
	if f.Sort != "" {
		if ranged != "" && ranged != f.Sort {
			return q, errors.New("a range and a sort must use the same field")
		}
		ranged = f.Sort
	}
	if ranged != "" {
		fields = append(fields, ranged)
	}

	var err error
	if q.index, err = p.find(fields); err != nil {
		return q, err
	}
	q.group = q.index.prefix(p.dir) + string(equal)
	if q.lo == "" {
		q.lo, q.hi = q.group, after(q.group)
	} else {
		q.lo, q.hi = q.group+q.lo, q.group+q.hi
	}
	return q, nil
}

func (f *folder) find(fields []string) (*index, error) {
	names := strings.Join(fields, ", ")
	for _, x := range f.indexes {
		if !slices.Equal(x.fields, fields) {
			continue
		}
		if !x.ready.Load() {
			return nil, fmt.Errorf("the index on %s for %s is still being built", f.pattern, names)
		}
		return x, nil
	}
	return nil, fmt.Errorf("no index on %s for %s", f.pattern, names)
}

// read returns the matching cards. A path to a card or field gives that one card.
func (q query) read(r pebble.Reader) (map[string]card, error) {
	cards := map[string]card{}
	if q.card != "" {
		c, err := q.readOne(r)
		if len(c) > 0 {
			cards[q.card] = c
		}
		return cards, err
	}
	if q.lo >= q.hi {
		return cards, nil
	}
	keys, err := r.NewIter(&pebble.IterOptions{LowerBound: []byte(q.lo), UpperBound: []byte(q.hi)})
	if err != nil {
		return nil, err
	}
	defer keys.Close()
	var data *pebble.Iterator
	if q.index != nil || q.desc {
		data, err = r.NewIter(nil)
		if err != nil {
			return nil, err
		}
		defer data.Close()
	}

	prefixLen := 0
	if q.index != nil {
		prefixLen = len(q.index.prefix(q.dir))
	}
	start, next := keys.First, keys.Next
	if q.desc {
		start, next = keys.Last, keys.Prev
	}
	size := 0
	for ok := start(); ok && (q.limit == 0 || len(cards) < q.limit); {
		var name string
		var c card
		if q.index != nil {
			rest := string(keys.Key()[prefixLen:])
			for range q.index.fields {
				rest = rest[encodedLen(rest):]
			}
			name = rest
			ok = next()
			c, err = readCard(data, q.dir+"/"+name)
		} else {
			var found bool
			if name, _, found = strings.Cut(string(keys.Key()[len(q.lo):]), "/"); !found {
				ok = next() // a field left from a schema where this folder was a card
				continue
			}
			if q.desc {
				ok = keys.SeekLT([]byte(q.lo + name + "/"))
				c, err = readCard(data, q.dir+"/"+name)
			} else {
				c, err = readCard(keys, q.dir+"/"+name)
				ok = keys.Valid()
			}
		}
		if err != nil {
			return nil, err
		}
		if size += len(name) + c.size(); size > maxRead {
			return nil, fmt.Errorf("result is over %d bytes, use a limit", maxRead)
		}
		cards[name] = c
	}
	return cards, keys.Error()
}

func (q query) readOne(r pebble.Reader) (card, error) {
	data, err := r.NewIter(nil)
	if err != nil {
		return nil, err
	}
	defer data.Close()
	cardPath := q.cardPath()
	c, err := readFields(data, cardPath, q.group)
	if err != nil {
		return nil, err
	}
	c.settle()
	if len(c) > 0 || q.field == "" {
		return c, nil
	}
	v, err := get(r, "d"+cardPath+"/"+q.field)
	if v != "" {
		c[q.field] = v
	}
	return c, err
}

func readCard(data *pebble.Iterator, path string) (card, error) {
	c, err := readFields(data, path, "d"+path+"/")
	c.settle()
	return c, err
}

// readFields reads the part of a card whose keys start with prefix, just as it is on disk.
func readFields(data *pebble.Iterator, path, prefix string) (card, error) {
	c := card{}
	prefixBytes := []byte(prefix)
	baseLen := 2 + len(path) // len("d" + path + "/")
	for ok := data.SeekGE(prefixBytes); ok && bytes.HasPrefix(data.Key(), prefixBytes); ok = data.Next() {
		v, err := data.ValueAndErr()
		if err != nil {
			return nil, err
		}
		c[string(data.Key()[baseLen:])] = string(v)
	}
	return c, data.Error()
}

func (db *DB) get(q query) (cards map[string]card, rev uint64, err error) {
	began := time.Now()
	db.reading <- struct{}{}
	defer func() {
		<-db.reading
		db.activity.reads.add(time.Since(began))
	}()
	snapshot := db.pebble.NewSnapshot()
	defer snapshot.Close()
	if rev, err = revision(snapshot); err != nil {
		return nil, 0, err
	}
	cards, err = q.read(snapshot)
	return cards, rev, err
}

func (q query) value(cards map[string]card) *value {
	return &value{card: cards[q.card], field: q.field}
}

// value is one card or field. It turns into JSON when it is first sent, so the writer doesn't have to wait
// for that, and every client it goes to gets the same text.
type value struct {
	card
	field string
	once  sync.Once
	text  []byte
	err   error
}

func (v *value) MarshalJSON() ([]byte, error) {
	v.once.Do(func() { v.text, v.err = json.Marshal(v.at(v.field)) })
	return v.text, v.err
}

// get returns "" for a missing key. No stored value is empty.
func get(r pebble.Reader, key string) (string, error) {
	v, closer, err := r.Get([]byte(key))
	if errors.Is(err, pebble.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer closer.Close()
	return string(v), nil
}

func revision(r pebble.Reader) (uint64, error) {
	text, err := get(r, "m/revision")
	if text == "" || err != nil {
		return 0, err
	}
	return strconv.ParseUint(text, 10, 64)
}

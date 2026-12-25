package main

import (
	"maps"
	"slices"
	"strings"

	"github.com/cockroachdb/pebble/v2"
)

type entry struct {
	name string
	key  string
}

type event struct {
	key  string
	card card
}

func (l *live) better(a, b string) bool {
	if l.desc {
		return a > b
	}
	return a < b
}

func (l *live) seekStart(keys *pebble.Iterator) bool {
	if l.desc {
		return keys.Last()
	}
	return keys.First()
}

func (l *live) step(keys *pebble.Iterator) (name, key string, ok bool) {
	key = string(keys.Key())
	if l.index != nil {
		name = l.index.name(l.dir, key)
		if l.desc {
			return name, key, keys.Prev()
		}
		return name, key, keys.Next()
	}
	var found bool
	if name, _, found = strings.Cut(key[len(l.lo):], "/"); !found {
		if l.desc {
			return "", "", keys.Prev()
		}
		return "", "", keys.Next()
	}
	key = l.lo + name + "/"
	if l.desc {
		return name, key, keys.SeekLT([]byte(key))
	}
	return name, key, keys.SeekGE([]byte(after(key)))
}

func (l *live) sorted() []entry {
	entries := make([]entry, 0, len(l.inTop))
	for name, key := range l.inTop {
		entries = append(entries, entry{name, key})
	}
	slices.SortFunc(entries, func(a, b entry) int {
		if l.better(a.key, b.key) {
			return -1
		}
		if l.better(b.key, a.key) {
			return 1
		}
		return 0
	})
	return entries
}

func (l *live) setWorst() {
	l.worst = entry{}
	for name, key := range l.inTop {
		if l.worst.name == "" || l.better(l.worst.key, key) {
			l.worst = entry{name, key}
		}
	}
}

func (l *live) initTop(r pebble.Reader) {
	l.inTop = map[string]string{}
	if l.lo >= l.hi {
		return
	}
	keys, err := r.NewIter(&pebble.IterOptions{LowerBound: []byte(l.lo), UpperBound: []byte(l.hi)})
	if err != nil {
		die(err)
	}
	defer keys.Close()
	for ok := l.seekStart(keys); ok && len(l.inTop) < l.limit; {
		name, key, nextOk := l.step(keys)
		if name != "" {
			l.inTop[name] = key
		}
		ok = nextOk
	}
	if err := keys.Error(); err != nil {
		die(err)
	}
	l.setWorst()
}

// refill adds up to l.limit-len(l.inTop) cards from pebble starting at from.
// Indexed ascending uses SeekGE(from) rather than after(from) so prefix-extending names are not skipped.
func (l *live) refill(r pebble.Reader, from string) []string {
	if l.lo >= l.hi {
		return nil
	}
	keys, err := r.NewIter(&pebble.IterOptions{LowerBound: []byte(l.lo), UpperBound: []byte(l.hi)})
	if err != nil {
		die(err)
	}
	defer keys.Close()
	var ok bool
	if l.desc {
		ok = keys.SeekLT([]byte(from))
	} else {
		ok = keys.SeekGE([]byte(from))
	}
	var added []string
	for ok && len(l.inTop) < l.limit {
		name, key, nextOk := l.step(keys)
		if name != "" {
			if _, in := l.inTop[name]; !in {
				l.inTop[name] = key
				added = append(added, name)
			}
		}
		ok = nextOk
	}
	if err := keys.Error(); err != nil {
		die(err)
	}
	return added
}

func (l *live) apply(r pebble.Reader, data **pebble.Iterator, events map[string]event) map[string]card {
	wasFull := len(l.inTop) == l.limit
	oldWorst := l.worst
	var evicted, added map[string]bool
	membership := false

	// Phase 1: remove leaving/demoted cards; hold back new cards strictly worse than oldWorst
	// so they cannot block better untouched cards during refill.
	for name, e := range events {
		oldKey, in := l.inTop[name]
		if e.key == "" || (wasFull && l.better(oldWorst.key, e.key)) {
			if in {
				delete(l.inTop, name)
				if evicted == nil {
					evicted = map[string]bool{}
				}
				evicted[name] = true
				membership = true
			}
			continue
		}
		if !in {
			if added == nil {
				added = map[string]bool{}
			}
			added[name] = true
			membership = true
		} else if (name == oldWorst.name && e.key != oldKey) || (!wasFull && l.better(oldWorst.key, e.key)) {
			membership = true
		}
		l.inTop[name] = e.key
	}

	// Phase 2: trim overflow or refill from oldWorst against committed pebble state.
	var refilled []string
	if len(l.inTop) > l.limit {
		sorted := l.sorted()
		for _, e := range sorted[l.limit:] {
			delete(l.inTop, e.name)
			if !added[e.name] {
				if evicted == nil {
					evicted = map[string]bool{}
				}
				evicted[e.name] = true
			}
		}
		l.worst = sorted[l.limit-1]
		membership = false
	} else if wasFull && len(l.inTop) < l.limit {
		refilled = l.refill(r, oldWorst.key)
		membership = true
	}
	if membership {
		l.setWorst()
	}

	delta := map[string]card{}
	for name := range evicted {
		if _, in := l.inTop[name]; !in {
			delta[name] = nil
		}
	}
	for name, e := range events {
		if _, in := l.inTop[name]; in {
			delta[name] = e.card
		}
	}
	for _, name := range refilled {
		if _, ok := events[name]; ok {
			continue
		}
		if *data == nil {
			var err error
			if *data, err = r.NewIter(nil); err != nil {
				die(err)
			}
		}
		c, err := readCard(*data, l.dir+"/"+name)
		if err != nil {
			die(err)
		}
		delta[name] = c
	}
	return delta
}

// notify works backwards from each changed card to the live queries it matters to.
func (db *DB) notify() {
	if len(db.lives) == 0 {
		return
	}
	news := map[*live]map[string]card{}
	var limited map[*live]map[string]event
	for _, ch := range db.changes {
		tell := func(group, key string, c card) {
			for lk, l := range db.lives[group] {
				if l.index != nil && (key < lk.lo || key >= lk.hi) {
					continue
				}
				if l.limit > 0 {
					k := key
					if l.index == nil {
						k = ""
						if len(c) > 0 {
							k = l.lo + ch.card + "/"
						}
					} else if len(c) == 0 {
						k = ""
					}
					_, in := l.inTop[ch.card]
					if !in && (k == "" || (len(l.inTop) == l.limit && !l.better(k, l.worst.key))) {
						continue
					}
					if limited == nil {
						limited = map[*live]map[string]event{}
					}
					if limited[l] == nil {
						limited[l] = map[string]event{}
					}
					limited[l][ch.card] = event{k, c}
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
			was, wasStart, wasStop := x.key(ch.dir, ch.card, ch.old)
			is, isStart, isStop := x.key(ch.dir, ch.card, ch.new)
			if was == is {
				if was != "" {
					tell(was[:wasStart], was, ch.new)
					tell(was[:wasStop], was, ch.new)
				}
				continue
			}
			// Old matches go first, so a card that still matches ends up as sent, not gone.
			if was != "" {
				tell(was[:wasStart], was, nil)
				tell(was[:wasStop], was, nil)
			}
			if is != "" {
				tell(is[:isStart], is, ch.new)
				tell(is[:isStop], is, ch.new)
			}
		}
	}
	if len(limited) > 0 {
		var data *pebble.Iterator
		for l, events := range limited {
			if delta := l.apply(db.pebble, &data, events); len(delta) > 0 {
				news[l] = delta
			}
		}
		if data != nil {
			data.Close()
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

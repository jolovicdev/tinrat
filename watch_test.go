package main

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

// view is what a client knows from the messages of one watch.
type view struct {
	*watch
	rev    uint64
	result map[string]any
	value  any
}

func (v *view) apply(t *testing.T, m message) {
	text, err := json.Marshal(m)
	if err != nil {
		t.Error(err)
	}
	var got struct {
		Rev                  uint64
		Result, Cards, Value json.RawMessage
		Gone                 []string
	}
	if err := json.Unmarshal(text, &got); err != nil {
		t.Error(err)
	}
	if got.Rev <= v.rev && v.rev > 0 {
		t.Errorf("revision went from %d to %d", v.rev, got.Rev)
	}
	v.rev = got.Rev
	switch {
	case got.Value != nil:
		v.value = nil
		json.Unmarshal(got.Value, &v.value)
	case got.Result != nil:
		v.result = map[string]any{}
		json.Unmarshal(got.Result, &v.result)
	default:
		if v.result == nil {
			t.Error("changes came before the first result")
			return
		}
		json.Unmarshal(got.Cards, &v.result)
		for _, name := range got.Gone {
			delete(v.result, name)
		}
	}
}

func (v *view) matches(t *testing.T, db *DB) bool {
	cards, _, err := db.get(v.query)
	if err != nil {
		t.Error(err)
	}
	if v.card != "" {
		var want any
		json.Unmarshal([]byte(text(v.query.value(cards))), &want)
		return v.rev > 0 && reflect.DeepEqual(v.value, want)
	}
	return v.result != nil && reflect.DeepEqual(v.result, plain(t, cards))
}

// watcher is a client with a few watches that it keeps restarting.
type watcher struct {
	mu     sync.Mutex
	out    *outbox
	views  map[int64]*view
	nextID int64
}

func (c *watcher) open(t *testing.T, db *DB, r *rand.Rand) {
	path := pick(r, "/users", "/users", "/users", "/users", "/users/a", "/users/a/city", "/users/b/address", "/messages/r1", "/messages/r10")
	f := Filter{}
	if path == "/users" {
		f = randomFilter(r)
		f.Desc = r.Intn(2) == 0
		f.Limit = pick(r, 0, 1, 2, 3, 5)
	}
	p, err := db.place(path)
	if err != nil {
		t.Error(err)
	}
	q, err := p.query(f)
	if err != nil {
		t.Error(err)
	}
	c.nextID++
	c.start(db, c.nextID, q)
}

func (c *watcher) start(db *DB, id int64, q query) {
	w := &watch{query: q, id: id, out: c.out}
	c.views[id] = &view{watch: w}
	db.watch(w)
}

func (c *watcher) run(t *testing.T, db *DB, r *rand.Rand) {
	for {
		all, ok := c.out.take()
		if !ok {
			return
		}
		c.mu.Lock()
		for _, m := range all {
			v := c.views[m.ID]
			switch {
			case v == nil: // stopped after the message was queued
			case m.Again:
				db.unwatch(v.watch)
				c.start(db, m.ID, v.query)
			case m.Error != "":
				t.Error(m.Error)
			default:
				v.apply(t, m)
			}
		}
		if r.Intn(3) == 0 {
			for id, v := range c.views {
				db.unwatch(v.watch)
				delete(c.views, id)
				c.open(t, db, r)
				break
			}
		}
		c.mu.Unlock()
		if r.Intn(4) == 0 {
			time.Sleep(time.Duration(r.Intn(4)) * time.Millisecond)
		}
	}
}

func TestWatchesMatchQueries(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	var clients []*watcher
	for i := range 8 {
		r := rand.New(rand.NewSource(int64(i)))
		c := &watcher{out: newOutbox(), views: map[int64]*view{}}
		for range 6 {
			c.open(t, db, r)
		}
		clients = append(clients, c)
		go c.run(t, db, r)
	}
	for round := range 15 {
		var saving sync.WaitGroup
		for i := range 4 {
			saving.Go(func() {
				r := rand.New(rand.NewSource(int64(round*10 + i)))
				for n := range 400 {
					do, path, v := randomSave(r)
					if err := db.do(do, path, v, nil); err != nil {
						t.Error(err)
					}
					if n%20 == 0 {
						db.sync()
					}
				}
			})
		}
		saving.Wait()
		db.sync()
		for _, c := range clients {
			deadline := time.Now().Add(5 * time.Second)
			for {
				c.mu.Lock()
				var wrong *view
				for _, v := range c.views {
					if !v.matches(t, db) {
						wrong = v
					}
				}
				c.mu.Unlock()
				if wrong == nil {
					break
				}
				if time.Now().After(deadline) {
					cards, _, _ := db.get(wrong.query)
					t.Fatalf("round %d: watch on %s %q..%q\n got %v %v\nwant %v", round, wrong.path(), wrong.lo, wrong.hi, wrong.result, wrong.value, plain(t, cards))
				}
				time.Sleep(time.Millisecond)
			}
		}
	}
	for _, c := range clients {
		c.mu.Lock()
		for id, v := range c.views {
			db.unwatch(v.watch)
			delete(c.views, id)
		}
		c.mu.Unlock()
		c.out.close()
	}
	db.sync()
	if len(db.lives) != 0 {
		t.Errorf("%d groups of live queries left without a client", len(db.lives))
	}
}

func (db *DB) mustWatch(t *testing.T, out *outbox, id int64, path string, f Filter) *watch {
	t.Helper()
	p, err := db.place(path)
	if err != nil {
		t.Fatal(err)
	}
	q, err := p.query(f)
	if err != nil {
		t.Fatal(err)
	}
	w := &watch{query: q, id: id, out: out}
	if err := db.watch(w); err != nil {
		t.Fatal(err)
	}
	return w
}

// next waits for one message and compares its JSON.
func (o *outbox) next(t *testing.T, want string) {
	t.Helper()
	timer := time.AfterFunc(5*time.Second, o.close)
	defer timer.Stop()
	all, ok := o.take()
	if !ok {
		t.Fatalf("nothing came, want %s", want)
	}
	for _, m := range all {
		if m.Rev > 0 {
			m.Rev = 1
		}
		text, _ := json.Marshal(m)
		if len(all) != 1 || string(text) != want {
			t.Fatalf("got %d messages, one is %s, want %s", len(all), text, want)
		}
	}
}

func (o *outbox) quiet(t *testing.T, db *DB) {
	t.Helper()
	db.sync()
	time.Sleep(20 * time.Millisecond)
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.replies)+len(o.news) > 0 {
		t.Fatal("told about something it doesn't watch")
	}
}

func TestWatchMessages(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	db.must(t, "set", "/users/leo", map[string]any{"city": "Paris", "age": 25, "online": true})
	paris, city := newOutbox(), newOutbox()
	db.mustWatch(t, paris, 1, "/users", Filter{Where: [][3]any{{"city", "==", "Paris"}, {"online", "==", true}}})
	db.mustWatch(t, city, 2, "/users/leo/city", Filter{})
	paris.next(t, `{"id":1,"rev":1,"result":{"leo":{"age":25,"city":"Paris","online":true}}}`)
	city.next(t, `{"id":2,"rev":1,"value":"Paris"}`)

	db.must(t, "set", "/users/leo/age", 26)
	paris.next(t, `{"id":1,"rev":1,"cards":{"leo":{"age":26,"city":"Paris","online":true}}}`)
	city.quiet(t, db)

	db.must(t, "set", "/users/bob", map[string]any{"city": "Rome", "online": true})
	db.must(t, "set", "/users/leo/age", 26)
	paris.quiet(t, db)

	db.must(t, "set", "/users/leo/city", "Rome")
	paris.next(t, `{"id":1,"rev":1,"gone":["leo"]}`)
	city.next(t, `{"id":2,"rev":1,"value":"Rome"}`)
	db.must(t, "delete", "/users/leo", nil)
	city.next(t, `{"id":2,"rev":1,"value":null}`)
	paris.quiet(t, db)

	db.must(t, "delete", "/users", nil)
	paris.next(t, `{"id":1,"again":true}`)
	city.next(t, `{"id":2,"again":true}`)
	db.must(t, "set", "/users/leo/city", "Paris")
	city.quiet(t, db)
}

func TestFieldWatchesCountOnlyTheirField(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	out := newOutbox()
	doc := map[string]any{"text": strings.Repeat("x", 500000)}
	for i := range 40 {
		field := fmt.Sprintf("f%d", i)
		doc[field] = map[string]any{"n": i}
		db.mustWatch(t, out, int64(i), "/private/doc/"+field, Filter{})
	}
	out.take()
	db.must(t, "set", "/private/doc", doc)
	time.Sleep(50 * time.Millisecond)
	all, _ := out.take()
	for _, m := range all {
		if want := fmt.Sprintf(`{"n":%d}`, m.ID); text(m.Value) != want {
			t.Fatalf("got %s, want %s", text(m), want)
		}
	}
	if len(all) != 40 {
		t.Errorf("%d of 40 watches were told", len(all))
	}
}

// TestFullOutbox leaves a client alone until one watch has too many cards waiting.
func TestFullOutbox(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	out := newOutbox()
	w := db.mustWatch(t, out, 1, "/private", Filter{})
	out.next(t, `{"id":1,"rev":1,"result":{}}`)
	save := func(from, to int) {
		for i := from; i < to; i++ {
			if err := db.do("set", fmt.Sprintf("/private/%d", i), map[string]any{"x": i}, nil); err != nil {
				t.Fatal(err)
			}
		}
		db.sync()
	}
	waiting := func() int {
		time.Sleep(50 * time.Millisecond)
		out.mu.Lock()
		defer out.mu.Unlock()
		return len(w.cards)
	}
	save(0, maxOutbox)
	save(0, maxOutbox)
	if n := waiting(); n != maxOutbox {
		t.Fatalf("%d cards waiting, want %d", n, maxOutbox)
	}
	save(maxOutbox, maxOutbox+1)
	if n := waiting(); n != 0 {
		t.Fatalf("%d cards still waiting", n)
	}
	out.next(t, `{"id":1,"again":true}`)
	db.onWriter(func() {
		if len(db.lives) != 0 {
			t.Error("the live query is still there")
		}
	})
}

// TestHeavyOutbox does the same with few but big cards, spread over two watches of one client.
func TestHeavyOutbox(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	out := newOutbox()
	db.mustWatch(t, out, 1, "/private", Filter{})
	out.next(t, `{"id":1,"rev":1,"result":{}}`)
	db.mustWatch(t, out, 2, "/messages/r1", Filter{})
	out.next(t, `{"id":2,"rev":1,"result":{}}`)
	big := map[string]any{"x": strings.Repeat("x", 1000000)}
	for i := range 10 {
		db.must(t, "set", fmt.Sprintf("/private/%d", i), big)
		db.must(t, "set", "/private/same", big)
		db.must(t, "set", fmt.Sprintf("/messages/r1/%d", i), big)
	}
	time.Sleep(50 * time.Millisecond)
	db.onWriter(func() {
		if len(db.lives) != 1 {
			t.Errorf("%d live queries, want only the one that still fits", len(db.lives))
		}
	})
	all, _ := out.take()
	again := 0
	for _, m := range all {
		if m.Again {
			again++
		}
	}
	if again != 1 || len(all) != 2 || out.waiting != 0 {
		t.Errorf("%d messages, %d of them again, %d bytes still waiting", len(all), again, out.waiting)
	}
}

func TestLimitedWatchTopK(t *testing.T) {
	gameSchema := Schema{"/games": {{"rating"}}}
	db := openTest(t, t.TempDir(), gameSchema)
	defer db.shut(t)

	seed := func(items map[string]map[string]any) {
		for name, c := range items {
			if err := db.do("set", "/games/"+name, c, nil); err != nil {
				t.Fatal(err)
			}
		}
		db.sync()
	}
	seed(map[string]map[string]any{
		"g1": {"rating": 2800, "moves": 1},
		"g2": {"rating": 2700, "moves": 1},
		"g3": {"rating": 2600, "moves": 1},
		"g4": {"rating": 2500, "moves": 1},
	})

	descOut, ascOut := newOutbox(), newOutbox()
	db.mustWatch(t, descOut, 1, "/games", Filter{Sort: "rating", Desc: true, Limit: 2})
	db.mustWatch(t, ascOut, 2, "/games", Filter{Sort: "rating", Desc: false, Limit: 2})
	descOut.next(t, `{"id":1,"rev":1,"result":{"g1":{"moves":1,"rating":2800},"g2":{"moves":1,"rating":2700}}}`)
	ascOut.next(t, `{"id":2,"rev":1,"result":{"g3":{"moves":1,"rating":2600},"g4":{"moves":1,"rating":2500}}}`)

	// Out-of-top-K insert and updates stay silent for descOut; g3 updates reach ascOut.
	db.must(t, "set", "/games/g5", map[string]any{"rating": 2650, "moves": 1})
	descOut.quiet(t, db)
	ascOut.quiet(t, db)
	db.must(t, "set", "/games/g3/moves", 2)
	db.must(t, "set", "/games/g3/rating", 2640)
	descOut.quiet(t, db)
	ascOut.next(t, `{"id":2,"rev":1,"cards":{"g3":{"moves":2,"rating":2640}}}`)

	// In-top-K non-indexed move delivers the updated card directly.
	db.must(t, "set", "/games/g1/moves", 2)
	descOut.next(t, `{"id":1,"rev":1,"cards":{"g1":{"moves":2,"rating":2800}}}`)
	ascOut.quiet(t, db)

	// Insert beating K-th card evicts oldWorst.
	db.must(t, "set", "/games/g6", map[string]any{"rating": 2750, "moves": 1})
	descOut.next(t, `{"id":1,"rev":1,"cards":{"g6":{"moves":1,"rating":2750}},"gone":["g2"]}`)
	ascOut.quiet(t, db)

	// Boundary tie on desc: higher byte name ("g6" > "g2" and "g7" > "g6") wins tie.
	db.must(t, "set", "/games/g7", map[string]any{"rating": 2750, "moves": 1})
	descOut.next(t, `{"id":1,"rev":1,"cards":{"g7":{"moves":1,"rating":2750}},"gone":["g6"]}`)
	// Tie worse than worst ("g0" < "g7" at 2750) stays silent.
	db.must(t, "set", "/games/g0", map[string]any{"rating": 2750, "moves": 1})
	descOut.quiet(t, db)

	// Improving oldWorst updates the cutoff so a card between old and new worst is dropped.
	db.must(t, "set", "/games/g7/rating", 2900)
	descOut.next(t, `{"id":1,"rev":1,"cards":{"g7":{"moves":1,"rating":2900}}}`)
	// Now top-2 is g7(2900), g1(2800); worst is g1(2800), not 2750.
	db.must(t, "set", "/games/g8", map[string]any{"rating": 2780, "moves": 1})
	descOut.quiet(t, db)

	// Newly inserted cards trimmed in the same batch do not emit spurious gone entries.
	db.onWriter(func() {
		if err := db.save(mustPlace(t, db, "/games/g9"), edit{"rating": "2950", "moves": "1"}); err != nil {
			t.Fatal(err)
		}
		if err := db.save(mustPlace(t, db, "/games/g10"), edit{"rating": "2850", "moves": "1"}); err != nil {
			t.Fatal(err)
		}
	})
	descOut.next(t, `{"id":1,"rev":1,"cards":{"g9":{"moves":1,"rating":2950}},"gone":["g1"]}`)

	// Demotion below an untouched card refills with the untouched card (g10 at 2850) and marks the demoted card gone.
	db.must(t, "set", "/games/g9/rating", 2790)
	descOut.next(t, `{"id":1,"rev":1,"cards":{"g10":{"moves":1,"rating":2850}},"gone":["g9"]}`)

	// Self-demotion when no untouched card beats the new rating keeps the card with updated fields.
	db.must(t, "set", "/games/g10/rating", 2820)
	descOut.next(t, `{"id":1,"rev":1,"cards":{"g10":{"moves":1,"rating":2820}}}`)

	// Delete refills from oldWorst.
	db.must(t, "delete", "/games/g10", nil)
	descOut.next(t, `{"id":1,"rev":1,"cards":{"g1":{"moves":2,"rating":2800}},"gone":["g10"]}`)

	// Deleting all K cards and inserting a worse card in the same batch refills with untouched better cards.
	db.onWriter(func() {
		for _, name := range []string{"g7", "g1"} {
			if err := db.replace(mustPlace(t, db, "/games/"+name), edit{}); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.save(mustPlace(t, db, "/games/worse"), edit{"rating": "100", "moves": "1"}); err != nil {
			t.Fatal(err)
		}
	})
	m := mustTakeOne(t, descOut)
	if text(m.Cards) != `{"g8":{"moves":1,"rating":2780},"g9":{"moves":1,"rating":2790}}` {
		t.Fatalf("got cards %s", text(m.Cards))
	}
	if len(m.Gone) != 2 || !((m.Gone[0] == "g1" && m.Gone[1] == "g7") || (m.Gone[0] == "g7" && m.Gone[1] == "g1")) {
		t.Fatalf("got gone %v, want g1 and g7", m.Gone)
	}

	// Asc prefix tie ("a" vs "ab" at same rating): deleting "a" refills with "ab", not skipping it via after().
	ascOut.next(t, `{"id":2,"rev":1,"cards":{"worse":{"moves":1,"rating":100}},"gone":["g3"]}`)
	db.must(t, "delete", "/games", nil)
	ascOut.next(t, `{"id":2,"again":true}`)
	descOut.next(t, `{"id":1,"again":true}`)
	seed(map[string]map[string]any{
		"a":  {"rating": 100},
		"ab": {"rating": 100},
		"b":  {"rating": 100},
	})
	prefixAsc := newOutbox()
	db.mustWatch(t, prefixAsc, 3, "/games", Filter{Sort: "rating", Desc: false, Limit: 1})
	prefixAsc.next(t, `{"id":3,"rev":1,"result":{"a":{"rating":100}}}`)

	// limit: 1 improving/worsening updates worst accurately.
	db.must(t, "set", "/games/a/rating", 50)
	prefixAsc.next(t, `{"id":3,"rev":1,"cards":{"a":{"rating":50}}}`)
	db.must(t, "set", "/games/c", map[string]any{"rating": 75})
	prefixAsc.quiet(t, db)
	db.must(t, "set", "/games/a/rating", 100)
	prefixAsc.next(t, `{"id":3,"rev":1,"cards":{"c":{"rating":75}},"gone":["a"]}`)
	db.must(t, "set", "/games/a", map[string]any{"rating": 100})
	db.must(t, "delete", "/games/c", nil)
	prefixAsc.next(t, `{"id":3,"rev":1,"cards":{"a":{"rating":100}},"gone":["c"]}`)
	db.must(t, "delete", "/games/a", nil)
	prefixAsc.next(t, `{"id":3,"rev":1,"cards":{"ab":{"rating":100}},"gone":["a"]}`)

	// Dropping below K opens the cutoff so worse inserts are delivered.
	db.must(t, "delete", "/games/ab", nil)
	prefixAsc.next(t, `{"id":3,"rev":1,"cards":{"b":{"rating":100}},"gone":["ab"]}`)
	db.must(t, "delete", "/games/b", nil)
	prefixAsc.next(t, `{"id":3,"rev":1,"gone":["b"]}`)
	db.must(t, "set", "/games/late", map[string]any{"rating": 9999})
	prefixAsc.next(t, `{"id":3,"rev":1,"cards":{"late":{"rating":9999}}}`)
}

func TestLimitedWatchNonFullWorstUpdate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		desc     bool
		best     int
		oldWorst int
		worsened int
	}{
		{name: "desc", desc: true, best: 2800, oldWorst: 2700, worsened: 2600},
		{name: "asc", desc: false, best: 2500, oldWorst: 2600, worsened: 2700},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openTest(t, t.TempDir(), Schema{"/games": {{"rating"}}})
			defer db.shut(t)

			db.must(t, "set", "/games/g1", map[string]any{"rating": tc.best})
			db.must(t, "set", "/games/g2", map[string]any{"rating": tc.oldWorst})

			out := newOutbox()
			w := db.mustWatch(t, out, 1, "/games", Filter{Sort: "rating", Desc: tc.desc, Limit: 3})
			out.next(t, fmt.Sprintf(`{"id":1,"rev":1,"result":{"g1":{"rating":%d},"g2":{"rating":%d}}}`, tc.best, tc.oldWorst))

			db.onWriter(func() {
				if got := len(w.live.inTop); got != 2 {
					t.Fatalf("len(inTop) = %d, want 2", got)
				}
				if got := w.live.worst.name; got != "g2" {
					t.Fatalf("initial worst = %q, want g2", got)
				}
			})

			db.must(t, "set", "/games/g1/rating", tc.worsened)
			out.next(t, fmt.Sprintf(`{"id":1,"rev":1,"cards":{"g1":{"rating":%d}}}`, tc.worsened))

			db.onWriter(func() {
				if got := w.live.worst.name; got != "g1" {
					t.Fatalf("worst after non-full demotion = %q, want g1", got)
				}
				if want := w.live.inTop["g1"]; w.live.worst.key != want {
					t.Fatalf("worst.key = %q, want %q", w.live.worst.key, want)
				}
			})
		})
	}
}

func mustPlace(t *testing.T, db *DB, path string) place {
	t.Helper()
	p, err := db.place(path)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLimitedWatchUnindexed(t *testing.T) {
	db := openTest(t, t.TempDir(), Schema{"/plain": {}})
	defer db.shut(t)

	for _, name := range []string{"a", "a-b", "a b", "ab"} {
		db.must(t, "set", "/plain/"+name, map[string]any{"n": 1})
	}
	// Inject a stale field without a slash (from an older schema where /plain was a card).
	db.onWriter(func() {
		if err := db.pebble.Set([]byte("d/plain/stale"), []byte(`1`), pebble.Sync); err != nil {
			t.Fatal(err)
		}
	})

	// Exact byte order with trailing slash: "a b/" < "a-b/" < "a/" < "ab/".
	asc, desc := newOutbox(), newOutbox()
	db.mustWatch(t, asc, 1, "/plain", Filter{Desc: false, Limit: 2})
	db.mustWatch(t, desc, 2, "/plain", Filter{Desc: true, Limit: 2})
	asc.next(t, `{"id":1,"rev":1,"result":{"a b":{"n":1},"a-b":{"n":1}}}`)
	desc.next(t, `{"id":2,"rev":1,"result":{"a":{"n":1},"ab":{"n":1}}}`)

	// Updates outside top-2 stay quiet.
	db.must(t, "set", "/plain/ab/n", 2)
	asc.quiet(t, db)
	desc.next(t, `{"id":2,"rev":1,"cards":{"ab":{"n":2}}}`)

	db.must(t, "set", "/plain/a b/n", 2)
	desc.quiet(t, db)
	asc.next(t, `{"id":1,"rev":1,"cards":{"a b":{"n":2}}}`)

	// Deleting inside top-2 refills cleanly while skipping stale keys.
	db.must(t, "delete", "/plain/a", nil)
	asc.quiet(t, db)
	desc.next(t, `{"id":2,"rev":1,"cards":{"a-b":{"n":1}},"gone":["a"]}`)

	db.must(t, "delete", "/plain/a b", nil)
	desc.quiet(t, db)
	asc.next(t, `{"id":1,"rev":1,"cards":{"ab":{"n":2}},"gone":["a b"]}`)
}

func TestLimitedWatchRangeAndEq(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)

	for name, c := range map[string]map[string]any{
		"a": {"city": "Paris", "age": 45},
		"b": {"city": "Paris", "age": 35},
		"c": {"city": "Paris", "age": 25},
		"d": {"city": "Paris", "age": 15},
		"e": {"city": "Rome", "age": 40},
	} {
		db.must(t, "set", "/users/"+name, c)
	}
	out := newOutbox()
	db.mustWatch(t, out, 1, "/users", Filter{
		Where: [][3]any{{"city", "==", "Paris"}, {"age", ">=", 20.0}, {"age", "<=", 50.0}},
		Sort:  "age",
		Desc:  true,
		Limit: 2,
	})
	out.next(t, `{"id":1,"rev":1,"result":{"a":{"age":45,"city":"Paris"},"b":{"age":35,"city":"Paris"}}}`)

	// Updating outside range or city stays quiet.
	db.must(t, "set", "/users/d/age", 18)
	db.must(t, "set", "/users/e/age", 49)
	db.must(t, "set", "/users/c/age", 30)
	out.quiet(t, db)

	// Leaving span refills from inside span.
	db.must(t, "set", "/users/a/age", 10)
	out.next(t, `{"id":1,"rev":1,"cards":{"c":{"age":30,"city":"Paris"}},"gone":["a"]}`)

	// Changing equality field out of Paris refills.
	db.must(t, "set", "/users/d/age", 22)
	out.quiet(t, db)
	db.must(t, "set", "/users/b/city", "Rome")
	out.next(t, `{"id":1,"rev":1,"cards":{"d":{"age":22,"city":"Paris"}},"gone":["b"]}`)
}

func TestLimitedWatchSharedAndIsolated(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)

	for name, age := range map[string]int{"a": 40, "b": 30, "c": 20, "d": 10} {
		db.must(t, "set", "/users/"+name, map[string]any{"age": age})
	}
	o1, o2, oAsc, o3, oAll := newOutbox(), newOutbox(), newOutbox(), newOutbox(), newOutbox()
	w1 := db.mustWatch(t, o1, 1, "/users", Filter{Sort: "age", Desc: true, Limit: 2})
	w2 := db.mustWatch(t, o2, 2, "/users", Filter{Sort: "age", Desc: true, Limit: 2})
	wAsc := db.mustWatch(t, oAsc, 3, "/users", Filter{Sort: "age", Desc: false, Limit: 2})
	w3 := db.mustWatch(t, o3, 4, "/users", Filter{Sort: "age", Desc: true, Limit: 3})
	wAll := db.mustWatch(t, oAll, 5, "/users", Filter{Sort: "age", Desc: true})
	for _, o := range []*outbox{o1, o2, oAsc, o3, oAll} {
		o.take()
	}

	db.onWriter(func() {
		if w1.live != w2.live {
			t.Error("identical limited watches should share one live query")
		}
		if got := len(db.lives[w1.group]); got != 4 {
			t.Errorf("got %d live queries in group, want 4", got)
		}
	})

	// Updating rank #3 (c) notifies limit:3 and unlimited, leaves both limit:2 desc watches quiet.
	db.must(t, "set", "/users/c/age", 21)
	o1.quiet(t, db)
	o2.quiet(t, db)
	o3.next(t, `{"id":4,"rev":1,"cards":{"c":{"age":21}}}`)
	oAll.next(t, `{"id":5,"rev":1,"cards":{"c":{"age":21}}}`)
	oAsc.next(t, `{"id":3,"rev":1,"cards":{"c":{"age":21}}}`)

	for _, w := range []*watch{w1, w2, wAsc, w3, wAll} {
		db.unwatch(w)
	}
	db.sync()
	db.onWriter(func() {
		if len(db.lives) != 0 {
			t.Errorf("%d live groups left after closing all watches", len(db.lives))
		}
	})
}

func TestLimitedWatchOverMaxTop(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)

	oTop, oOver, oAll := newOutbox(), newOutbox(), newOutbox()
	top := db.mustWatch(t, oTop, 1, "/users", Filter{Sort: "age", Limit: maxTop})
	over := db.mustWatch(t, oOver, 2, "/users", Filter{Sort: "age", Desc: true, Limit: maxTop + 1})
	all := db.mustWatch(t, oAll, 3, "/users", Filter{Sort: "age"})
	db.onWriter(func() {
		if top.live.inTop == nil {
			t.Error("a limit of maxTop should have a top list")
		}
		if over.live != all.live || over.live.inTop != nil {
			t.Error("a limit over maxTop should share the unlimited live query")
		}
	})
	for _, o := range []*outbox{oTop, oOver, oAll} {
		o.take()
	}
	db.must(t, "set", "/users/leo/age", 25)
	oOver.next(t, `{"id":2,"rev":1,"cards":{"leo":{"age":25}}}`)

	for _, w := range []*watch{top, over, all} {
		db.unwatch(w)
	}
	db.sync()
	db.onWriter(func() {
		if len(db.lives) != 0 {
			t.Errorf("%d live groups left after closing all watches", len(db.lives))
		}
	})
}

func TestClientsShareText(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)

	for i, path := range []string{"/users", "/users/leo", "/users/leo/city"} {
		a, b := newOutbox(), newOutbox()
		for _, o := range []*outbox{a, b} {
			defer db.unwatch(db.mustWatch(t, o, 1, path, Filter{}))
			o.take()
		}
		db.must(t, "set", "/users/leo", map[string]any{"city": i})
		var texts []*byte
		for _, o := range []*outbox{a, b} {
			m := mustTakeOne(t, o)
			v := m.Value
			if v == nil {
				v = m.Cards["leo"]
			}
			text, err := v.MarshalJSON()
			if err != nil {
				t.Fatal(err)
			}
			texts = append(texts, &text[0])
		}
		if texts[0] != texts[1] {
			t.Errorf("two clients watching %s got a text of their own", path)
		}
	}
}

func TestLimitedWatchSecondViewerJoin(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)

	for i := range 6 {
		db.must(t, "set", fmt.Sprintf("/users/u%d", i), map[string]any{"age": i * 10})
	}
	q, err := mustPlace(t, db, "/users").query(Filter{Sort: "age", Desc: true, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	v1 := &view{watch: &watch{query: q, id: 1, out: newOutbox()}}
	if err := db.watch(v1.watch); err != nil {
		t.Fatal(err)
	}
	v1.apply(t, mustTakeOne(t, v1.out))

	// Update before and during second viewer join.
	db.must(t, "set", "/users/u6", map[string]any{"age": 100})
	v2 := &view{watch: &watch{query: q, id: 2, out: newOutbox()}}
	if err := db.watch(v2.watch); err != nil {
		t.Fatal(err)
	}
	db.must(t, "set", "/users/u7", map[string]any{"age": 110})
	db.must(t, "delete", "/users/u7", nil)

	db.onWriter(func() {
		if v1.live != v2.live {
			t.Error("second viewer did not join existing live query")
		}
	})
	for _, v := range []*view{v1, v2} {
		deadline := time.Now().Add(5 * time.Second)
		for {
			drainView(t, v)
			if v.matches(t, db) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("viewer %d did not converge", v.id)
			}
			time.Sleep(time.Millisecond)
		}
	}
}

func mustTakeOne(t *testing.T, o *outbox) message {
	t.Helper()
	timer := time.AfterFunc(5*time.Second, o.close)
	defer timer.Stop()
	all, ok := o.take()
	if !ok || len(all) != 1 {
		t.Fatalf("got %d messages, ok=%v", len(all), ok)
	}
	return all[0]
}

func drainView(t *testing.T, v *view) {
	t.Helper()
	v.out.mu.Lock()
	empty := len(v.out.replies) == 0 && len(v.out.news) == 0
	v.out.mu.Unlock()
	if empty {
		return
	}
	all, ok := v.out.take()
	if !ok {
		return
	}
	for _, m := range all {
		v.apply(t, m)
	}
}

func TestLimitedWatchDeleteFolder(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)

	db.must(t, "set", "/users/a", map[string]any{"age": 30})
	out := newOutbox()
	db.mustWatch(t, out, 1, "/users", Filter{Sort: "age", Desc: true, Limit: 2})
	out.next(t, `{"id":1,"rev":1,"result":{"a":{"age":30}}}`)

	db.must(t, "delete", "/users", nil)
	out.next(t, `{"id":1,"again":true}`)
	db.onWriter(func() {
		if len(db.lives) != 0 {
			t.Errorf("%d live groups left after folder delete", len(db.lives))
		}
	})
	db.must(t, "set", "/users/b", map[string]any{"age": 50})
	out.quiet(t, db)
}

func TestLimitedWatchScale(t *testing.T) {
	const (
		totalGames  = 5000
		viewers     = 100
		topK        = 10
		moveUpdates = 2000
	)
	schema := Schema{"/games": {{"live", "rating"}}}
	db := openTest(t, t.TempDir(), schema)
	defer db.shut(t)

	// Seed 5,000 live games with distinct ratings 0..4999.
	for i := range totalGames {
		if err := db.do("set", fmt.Sprintf("/games/g%04d", i), map[string]any{
			"live":   true,
			"rating": i,
			"moves":  0,
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	db.sync()

	p := mustPlace(t, db, "/games")
	q, err := p.query(Filter{
		Where: [][3]any{{"live", "==", true}},
		Sort:  "rating",
		Desc:  true,
		Limit: topK,
	})
	if err != nil {
		t.Fatal(err)
	}

	views := make([]*view, viewers)
	for i := range viewers {
		v := &view{watch: &watch{query: q, id: int64(i + 1), out: newOutbox()}}
		if err := db.watch(v.watch); err != nil {
			t.Fatal(err)
		}
		v.apply(t, mustTakeOne(t, v.out))
		views[i] = v
	}
	db.onWriter(func() {
		if len(db.lives) != 1 || len(db.lives[q.group]) != 1 {
			t.Fatalf("expected 1 shared live query across %d viewers, got %d groups", viewers, len(db.lives))
		}
	})

	// Phase 1: 2,000 moves strictly outside top-10 must deliver ZERO messages to all 100 viewers.
	start := time.Now()
	r := rand.New(rand.NewSource(42))
	for i := range moveUpdates {
		id := r.Intn(totalGames - topK) // 0..4989, strictly below top-10 (4990..4999)
		if err := db.do("set", fmt.Sprintf("/games/g%04d/moves", id), i+1, nil); err != nil {
			t.Fatal(err)
		}
	}
	db.sync()
	elapsedQuiet := time.Since(start)
	time.Sleep(25 * time.Millisecond)
	for _, v := range views {
		v.out.mu.Lock()
		n := len(v.out.replies) + len(v.out.news)
		v.out.mu.Unlock()
		if n != 0 {
			t.Fatalf("viewer %d received %d messages for out-of-top-%d moves", v.id, n, topK)
		}
	}

	// Phase 2: mixed top-10 moves, out-of-top-10 moves, promotions, and finishes.
	delivered := 0
	for i := range 200 {
		id := r.Intn(totalGames - topK)
		if err := db.do("set", fmt.Sprintf("/games/g%04d/moves", id), 10000+i, nil); err != nil {
			t.Fatal(err)
		}
	}
	db.must(t, "set", "/games/g4995/moves", 99)
	db.must(t, "set", "/games/g0001/rating", 6000) // evicts g4990
	db.must(t, "set", "/games/g4999/live", false)  // finishes, refills g4990
	db.sync()

	deadline := time.Now().Add(5 * time.Second)
	for _, v := range views {
		for {
			v.out.mu.Lock()
			has := len(v.out.replies) > 0 || len(v.out.news) > 0
			v.out.mu.Unlock()
			if has {
				all, ok := v.out.take()
				if ok {
					for _, m := range all {
						delivered += len(m.Cards) + len(m.Gone)
						v.apply(t, m)
					}
				}
			}
			if v.matches(t, db) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("viewer %d did not converge to top-%d", v.id, topK)
			}
			time.Sleep(time.Millisecond)
		}
	}
	t.Logf("scale: %d games, %d viewers, %d out-of-top-%d moves in %v (0 delivered); mixed phase delivered %d card events across all viewers",
		totalGames, viewers, moveUpdates, topK, elapsedQuiet, delivered)

	for _, v := range views {
		db.unwatch(v.watch)
	}
	db.sync()
	db.onWriter(func() {
		if len(db.lives) != 0 {
			t.Errorf("%d live groups left after closing scale viewers", len(db.lives))
		}
	})
}

func BenchmarkLimitedWatchLichess(b *testing.B) {
	const (
		totalGames = 5000
		viewers    = 100
		topK       = 10
	)
	schema := Schema{"/games": {{"live", "rating"}}}
	db := openTest(b, b.TempDir(), schema)
	defer db.shut(b)

	for i := range totalGames {
		if err := db.do("set", fmt.Sprintf("/games/g%04d", i), map[string]any{
			"live":   true,
			"rating": i,
			"moves":  0,
		}, nil); err != nil {
			b.Fatal(err)
		}
	}
	db.sync()

	p, err := db.place("/games")
	if err != nil {
		b.Fatal(err)
	}
	q, err := p.query(Filter{
		Where: [][3]any{{"live", "==", true}},
		Sort:  "rating",
		Desc:  true,
		Limit: topK,
	})
	if err != nil {
		b.Fatal(err)
	}

	outs := make([]*outbox, viewers)
	watches := make([]*watch, viewers)
	var drain sync.WaitGroup
	var mu sync.Mutex
	var delivered int64
	for i := range viewers {
		out := newOutbox()
		outs[i] = out
		w := &watch{query: q, id: int64(i + 1), out: out}
		if err := db.watch(w); err != nil {
			b.Fatal(err)
		}
		watches[i] = w
		out.take()
		drain.Go(func() {
			for {
				all, ok := out.take()
				if !ok {
					return
				}
				var n int64
				for _, m := range all {
					n += int64(len(m.Cards) + len(m.Gone))
				}
				mu.Lock()
				delivered += n
				mu.Unlock()
			}
		})
	}
	defer func() {
		for _, w := range watches {
			db.unwatch(w)
		}
		for _, out := range outs {
			out.close()
		}
		drain.Wait()
	}()

	// Precompute paths to avoid fmt.Sprintf overhead in the timed loop.
	paths := make([]string, totalGames)
	for i := range totalGames {
		paths[i] = fmt.Sprintf("/games/g%04d/moves", i)
	}

	b.ResetTimer()
	for i := range b.N {
		// Mirror Lichess distribution: uniform across all 5,000 live games (~0.2% hit top-10).
		if err := db.do("set", paths[i%totalGames], i+1, nil); err != nil {
			b.Fatal(err)
		}
		if (i+1)%100 == 0 {
			db.sync()
		}
	}
	db.sync()
	b.StopTimer()

	mu.Lock()
	got := delivered
	mu.Unlock()
	b.ReportMetric(float64(got)/float64(max(b.N, 1)), "delivered/move")
}

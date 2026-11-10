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

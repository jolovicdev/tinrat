package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

var testSchema = Schema{
	"/users": {
		{"city", "age"},
		{"city", "online"},
		{"age"},
		{"city"},
		{"address/zip"},
	},
	"/messages/*": {{"sent"}},
	"/private":    {},
}

func openTest(t testing.TB, dir string, schema Schema) *DB {
	t.Helper()
	db, err := Open(dir, schema)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// shut waits for the writer to go idle. Only tests need it: the server just dies.
func (db *DB) shut(t testing.TB) {
	t.Helper()
	db.sync()
	close(db.requests)
	for range 200 {
		if err := closeQuietly(db); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("database didn't close")
}

func closeQuietly(db *DB) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	return db.pebble.Close()
}

func (db *DB) onWriter(f func()) {
	done := make(chan struct{})
	db.requests <- request{do: func() error { f(); return nil }, done: func(uint64, error) { close(done) }}
	<-done
}

func (db *DB) sync() { db.onWriter(func() {}) }

// do sends one request the way a client does.
func (db *DB) do(do, path string, v any, done func(uint64, error)) error {
	text, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p, err := db.place(path)
	if err != nil {
		return err
	}
	c := &conn{server: &server{db: db}, out: newOutbox()}
	if err := c.save(ask{Do: do, Path: path, Value: text}, p); err != nil {
		return err
	}
	if done != nil {
		// Runs right after the save's own reply, in the same order as the saves.
		db.requests <- request{done: func(rev uint64, _ error) {
			all, _ := c.out.take()
			if all[0].Error != "" {
				err = errors.New(all[0].Error)
			}
			done(rev, err)
		}}
	}
	return nil
}

func (db *DB) must(t testing.TB, do, path string, v any) {
	t.Helper()
	result := make(chan error, 1)
	if err := db.do(do, path, v, func(_ uint64, err error) { result <- err }); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func (db *DB) folder(t testing.TB, path string, f Filter) map[string]any {
	t.Helper()
	p, err := db.place(path)
	if err != nil {
		t.Fatal(err)
	}
	q, err := p.query(f)
	if err != nil {
		t.Fatal(err)
	}
	cards, _, err := db.get(q)
	if err != nil {
		t.Fatal(err)
	}
	return plain(t, cards)
}

func (db *DB) expect(t testing.TB, path, want string) {
	t.Helper()
	p, _ := db.place(path)
	q, _ := p.query(Filter{})
	cards, _, err := db.get(q)
	if err != nil {
		t.Fatal(err)
	}
	if got := text(q.value(cards)); got != want {
		t.Fatalf("%s is %s, want %s", path, got, want)
	}
}

func text(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return err.Error()
	}
	return string(b)
}

func plain(t testing.TB, v any) map[string]any {
	t.Helper()
	text, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(text, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// model is the database as a tree of Go maps, written without looking at how card does it.
type model map[string]any

func (m model) apply(do, path string, v any) {
	names := strings.Split(path[1:], "/")
	v = copyTree(v)
	var walk func(node map[string]any, names []string)
	walk = func(node map[string]any, names []string) {
		name := names[0]
		if len(names) > 1 {
			child, ok := node[name].(map[string]any)
			if !ok {
				if do == "delete" || prune(v) == nil {
					return
				}
				child = map[string]any{}
				node[name] = child
			}
			walk(child, names[1:])
			if len(child) == 0 {
				delete(node, name)
			}
			return
		}
		switch {
		case do == "delete":
			v = nil
		case do == "update":
			v = merge(node[name], v)
		}
		if v = prune(v); v == nil {
			delete(node, name)
		} else {
			node[name] = v
		}
	}
	walk(m, names)
}

func merge(old, new any) any {
	n, ok := new.(map[string]any)
	if !ok {
		return new
	}
	o, ok := old.(map[string]any)
	if !ok {
		if prune(new) == nil {
			return old
		}
		o = map[string]any{}
	}
	for name, v := range n {
		o[name] = merge(o[name], v)
	}
	return o
}

func prune(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	for name := range m {
		if m[name] = prune(m[name]); m[name] == nil {
			delete(m, name)
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

func copyTree(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	m = maps.Clone(m)
	for name := range m {
		m[name] = copyTree(m[name])
	}
	return m
}

func pick[T any](r *rand.Rand, from ...T) T { return from[r.Intn(len(from))] }

func randomCard(r *rand.Rand) map[string]any {
	c := map[string]any{}
	set := func(field string, v any) {
		if r.Intn(4) > 0 {
			c[field] = v
		}
	}
	set("city", pick[any](r, "Paris", "Parish", "Rome", "", 7.0, nil))
	set("age", pick[any](r, float64(r.Intn(40)), -2.5, "old", true, []any{1.0, "x"}))
	set("online", r.Intn(2) == 0)
	set("address", pick[any](r, "none", nil, map[string]any{}, map[string]any{"zip": float64(r.Intn(5)), "street": map[string]any{"name": "x"}}))
	return c
}

// randomSave returns one request on a few cards, so many of them hit the same card in one batch.
func randomSave(r *rand.Rand) (do, path string, v any) {
	folder := pick(r, "/users", "/users", "/messages/r1", "/messages/r10")
	path = folder + "/" + pick(r, "a", "b", "a-b", "ab", "é", "10", "9")
	switch r.Intn(12) {
	case 0, 1, 2:
		return "set", path, randomCard(r)
	case 3, 4, 5:
		return "update", path, randomCard(r)
	case 6, 7:
		field := pick(r, "city", "age", "address", "address/zip", "address/street")
		return pick(r, "set", "update"), path + "/" + field, pick[any](r, "Paris", 3.0, nil, map[string]any{"name": 1.0}, map[string]any{"zip": 2.0})
	case 8, 9:
		return "delete", path, nil
	case 10:
		return "delete", path + "/" + pick(r, "city", "address", "address/zip"), nil
	}
	if r.Intn(5) > 0 {
		return "set", path + "/sent", float64(r.Intn(100))
	}
	return "delete", folder, nil
}

func (m model) check(t testing.TB, db *DB) {
	t.Helper()
	for path, want := range m.folders() {
		if got := db.folder(t, path, Filter{}); !reflect.DeepEqual(any(got), want) {
			t.Fatalf("%s differs\n got %v\nwant %v", path, got, want)
		}
	}
}

func (m model) folders() map[string]any {
	all := map[string]any{}
	for _, path := range []string{"/users", "/messages/r1", "/messages/r10"} {
		all[path] = fieldAt(map[string]any(m), path[1:])
		if all[path] == nil {
			all[path] = map[string]any{}
		}
	}
	return all
}

func TestSavesMatchMap(t *testing.T) {
	for seed := range int64(5) {
		r := rand.New(rand.NewSource(seed))
		dir := t.TempDir()
		db := openTest(t, dir, testSchema)
		m := model{}
		for i := range 4000 {
			do, path, v := randomSave(r)
			m.apply(do, path, v)
			if err := db.do(do, path, v, nil); err != nil {
				t.Fatal(err)
			}
			if i%500 == 0 {
				db.sync()
				m.check(t, db)
			}
		}
		db.shut(t)
		db = openTest(t, dir, testSchema)
		m.check(t, db)
		db.shut(t)
	}
}

// TestKill kills a process that is saving. What's left must be the saves up to some point,
// and that point can't be before the last confirmed save.
func TestKill(t *testing.T) {
	if dir := os.Getenv("TINRAT_KILL_DIR"); dir != "" {
		db := openTest(t, dir, testSchema)
		seed, _ := strconv.ParseInt(os.Getenv("TINRAT_KILL_SEED"), 10, 64)
		r := rand.New(rand.NewSource(seed))
		for i := 1; ; i++ {
			do, path, v := randomSave(r)
			if err := db.do(do, path, v, func(uint64, error) { fmt.Printf("saved %d\n", i) }); err != nil {
				t.Fatal(err)
			}
		}
	}
	for seed := range int64(6) {
		dir := t.TempDir()
		cmd := exec.Command(os.Args[0], "-test.run=^TestKill$")
		cmd.Env = append(os.Environ(), "TINRAT_KILL_DIR="+dir, fmt.Sprint("TINRAT_KILL_SEED=", seed))
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		saved, last := 0, 200+rand.Intn(3000)
		for lines := bufio.NewScanner(stdout); lines.Scan(); {
			fmt.Sscanf(lines.Text(), "saved %d", &saved)
			if saved == last {
				cmd.Process.Kill()
			}
		}
		cmd.Wait()
		if saved < last {
			t.Fatalf("the child stopped by itself after %d saves", saved)
		}

		db := openTest(t, dir, testSchema)
		got := map[string]any{}
		for _, path := range []string{"/users", "/messages/r1", "/messages/r10"} {
			got[path] = db.folder(t, path, Filter{})
		}
		r := rand.New(rand.NewSource(seed))
		m := model{}
		found := false
		for i := 1; i <= saved+3*maxBatch && !found; i++ {
			m.apply(randomSave(r))
			found = i >= saved && reflect.DeepEqual(got, m.folders())
		}
		if !found {
			t.Fatalf("seed %d: no point after save %d matches what was left on disk", seed, saved)
		}
		checkIndexes(t, db)
		db.shut(t)
	}
}

func TestTooBig(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	half := strings.Repeat("x", maxCard/2)
	db.must(t, "set", "/users/a", map[string]any{"one": half})
	result := make(chan error, 1)
	if err := db.do("set", "/users/a/two", half, func(_ uint64, err error) { result <- err }); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err == nil {
		t.Error("a card over the limit was saved")
	}
	if got := db.folder(t, "/users", Filter{})["a"].(map[string]any); got["two"] != nil || got["one"] != half {
		t.Error("a refused save changed the card")
	}
	if err := db.do("set", "/users/a", map[string]any{"one": half, "two": half}, nil); err == nil {
		t.Error("a card over the limit was accepted")
	}
	tiny := map[string]any{}
	for i := range maxCard / fieldCost {
		tiny[strconv.Itoa(i)] = 1
	}
	if err := db.do("set", "/users/a", tiny, nil); err == nil {
		t.Error("a card with too many fields was accepted")
	}
	var list any = "x"
	for range maxDepth - 2 {
		list = []any{list}
	}
	db.must(t, "set", "/users/deep/a/list", list)
	for path, v := range map[string]any{
		"/users/deep/a/list":                      []any{list},
		"/users/deep/a/b/list":                    map[string]any{"x": list},
		"/users/deep" + strings.Repeat("/a", 101): 1,
	} {
		if err := db.do("set", path, v, nil); err == nil {
			t.Errorf("a value that is too deep was accepted at %.30s", path)
		}
	}
	db.must(t, "set", "/users/html", map[string]any{"x": strings.Repeat("<", maxCard/2)})
	for i := range 40 {
		db.must(t, "set", fmt.Sprintf("/private/%d", i), map[string]any{"x": half})
	}
	p, _ := db.place("/private")
	q, _ := p.query(Filter{})
	if _, _, err := db.get(q); err == nil {
		t.Error("a read over the limit went through")
	}
	if got := db.folder(t, "/private", Filter{Limit: 5}); len(got) != 5 {
		t.Errorf("limit 5 returned %d cards", len(got))
	}
}

func TestCacheStaysSmall(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	name := strings.Repeat("x", 900)
	for i := range 2 * maxCached / len(name) {
		if err := db.do("delete", fmt.Sprintf("/users/%s%d", name, i), nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	db.onWriter(func() {
		if db.cached > maxCached+maxBatch*maxPath {
			t.Errorf("%d bytes cached, the limit is %d", db.cached, maxCached)
		}
	})
}

package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

// checkIndexes compares every index key on disk with the keys the cards should have.
func checkIndexes(t testing.TB, db *DB) {
	t.Helper()
	want := map[string]bool{}
	got := map[string]bool{}
	data, err := db.pebble.NewIter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	for ok := data.First(); ok; {
		if data.Key()[0] == 'i' {
			got[string(data.Key())] = true
		}
		if data.Key()[0] != 'd' {
			ok = data.Next()
			continue
		}
		p, err := db.place(string(data.Key()[1:]))
		if err != nil {
			ok = data.Next()
			continue
		}
		c, err := readCard(data, p.cardPath())
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range p.indexes {
			if key, _, _ := x.key(p.dir, p.card, c); key != "" {
				want[key] = true
			}
		}
		ok = data.Valid()
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%d index keys on disk, want %d", len(got), len(want))
	}
}

// matches answers the filter for one card without an index.
func (f Filter) matches(card map[string]any) bool {
	for _, w := range f.Where {
		v := fieldAt(card, w[0].(string))
		if fmt.Sprintf("%T", v) != fmt.Sprintf("%T", w[2]) {
			return false
		}
		c := compareValues(v, w[2])
		if !map[string]bool{"==": c == 0, ">": c > 0, ">=": c >= 0, "<": c < 0, "<=": c <= 0}[w[1].(string)] {
			return false
		}
	}
	if f.Sort != "" {
		switch fieldAt(card, f.Sort).(type) {
		case bool, float64, string:
		default:
			return false
		}
	}
	return true
}

func compareValues(a, b any) int {
	rank := func(v any) int {
		switch v := v.(type) {
		case bool:
			if v {
				return 1
			}
			return 0
		case float64:
			return 2
		}
		return 3
	}
	if d := rank(a) - rank(b); d != 0 {
		return d
	}
	switch a := a.(type) {
	case float64:
		return cmp.Compare(a, b.(float64))
	case string:
		return strings.Compare(a, b.(string))
	}
	return 0
}

func randomFilter(r *rand.Rand) Filter {
	city := [3]any{"city", "==", pick[any](r, "Paris", "Parish", "Rome", "", 7.0)}
	age := func(op string) [3]any {
		return [3]any{"age", op, pick[any](r, float64(r.Intn(40)), -2.5, "old", "", true, false)}
	}
	return pick(r,
		Filter{},
		Filter{Where: [][3]any{city}},
		Filter{Where: [][3]any{city, age("==")}},
		Filter{Where: [][3]any{city, age(pick(r, ">", ">=", "<", "<="))}},
		Filter{Where: [][3]any{city, age(">"), age("<=")}},
		Filter{Where: [][3]any{city, {"online", "==", true}}},
		Filter{Where: [][3]any{city}, Sort: "age"},
		Filter{Where: [][3]any{age(pick(r, ">=", "<"))}, Sort: "age"},
		Filter{Sort: "address/zip"},
	)
}

func TestQueriesMatchFullScan(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	for range 30 {
		for range 60 {
			if err := db.do("set", fmt.Sprintf("/users/%d", r.Intn(80)), randomCard(r), nil); err != nil {
				t.Fatal(err)
			}
		}
		db.sync()
		all := db.folder(t, "/users", Filter{})
		for range 60 {
			f := randomFilter(r)
			want := map[string]any{}
			for name, c := range all {
				if f.matches(c.(map[string]any)) {
					want[name] = c
				}
			}
			if got := db.folder(t, "/users", f); !reflect.DeepEqual(got, want) {
				t.Fatalf("%+v\n got %v\nwant %v", f, got, want)
			}
			if f.Sort == "" || len(want) == 0 {
				continue
			}
			f.Desc, f.Limit = r.Intn(2) == 0, 1+r.Intn(len(want))
			names := []string{}
			for name := range want {
				names = append(names, name)
			}
			at := func(name string) any { return fieldAt(want[name], f.Sort) }
			slices.SortFunc(names, func(a, b string) int {
				return cmp.Or(compareValues(at(a), at(b)), strings.Compare(a, b))
			})
			if f.Desc {
				slices.Reverse(names)
			}
			first := map[string]any{}
			for _, name := range names[:f.Limit] {
				first[name] = want[name]
			}
			if got := db.folder(t, "/users", f); !reflect.DeepEqual(got, first) {
				t.Fatalf("%+v\n got %v\nwant %v", f, got, first)
			}
		}
	}
	checkIndexes(t, db)
}

func fieldAt(v any, field string) any {
	for _, name := range strings.Split(field, "/") {
		node, _ := v.(map[string]any)
		v = node[name]
	}
	return v
}

func TestQueryErrors(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	for want, f := range map[string]Filter{
		"no index on /users for city, name": {Where: [][3]any{{"city", "==", "Paris"}, {"name", "==", "x"}}},
		"no index on /users for online":     {Where: [][3]any{{"online", "==", true}}},
		"before the range":                  {Where: [][3]any{{"age", ">", 1.0}, {"city", "==", "Paris"}}},
		"one field":                         {Where: [][3]any{{"age", ">", 1.0}, {"city", ">", "Paris"}}},
		"same field":                        {Where: [][3]any{{"age", ">", 1.0}}, Sort: "city"},
		"unknown comparison":                {Where: [][3]any{{"age", "!=", 1.0}}},
		"can't compare":                     {Where: [][3]any{{"age", "==", nil}}},
		"negative":                          {Limit: -1},
	} {
		p, _ := db.place("/users")
		if _, err := p.query(f); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: got %v, want %s", f, err, want)
		}
	}
	p, _ := db.place("/users/leo")
	if _, err := p.query(Filter{Limit: 1}); err == nil {
		t.Error("filtered a single card")
	}
}

func TestReadOne(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	db.must(t, "set", "/users/leo", map[string]any{"city": "Paris", "address": map[string]any{"zip": 1, "street": "x"}})
	db.must(t, "set", "/users/leo2", map[string]any{"city": "Rome"})
	for path, want := range map[string]string{
		"/users/leo":              `{"address":{"street":"x","zip":1},"city":"Paris"}`,
		"/users/leo/city":         `"Paris"`,
		"/users/leo/address":      `{"street":"x","zip":1}`,
		"/users/leo/address/zip":  `1`,
		"/users/leo/addr":         `null`,
		"/users/leo/city/nothing": `null`,
		"/users/le":               `null`,
	} {
		db.expect(t, path, want)
	}
}

// TestIndexLater adds an index to a full database while saves go on, then drops another one.
func TestIndexLater(t *testing.T) {
	dir := t.TempDir()
	r := rand.New(rand.NewSource(1))
	before := Schema{"/users": {{"city"}}, "/messages/*": {}}
	db := openTest(t, dir, before)
	for i := range 5 * buildStep {
		if err := db.do("set", fmt.Sprintf("/messages/r%d/m%d", i%3, i), map[string]any{"sent": i}, nil); err != nil {
			t.Fatal(err)
		}
		if err := db.do("set", fmt.Sprintf("/users/u%d", i%300), randomCard(r), nil); err != nil {
			t.Fatal(err)
		}
	}
	db.shut(t)

	db = openTest(t, dir, Schema{"/users": {{"age"}, {"city"}}, "/messages/*": {{"sent"}}})
	p, _ := db.place("/messages/r1")
	bySent := Filter{Where: [][3]any{{"sent", ">=", 0.0}}}
	if _, err := p.query(bySent); err == nil {
		t.Error("the index was ready before it was built")
	}
	for i := 0; ; i++ {
		db.must(t, "set", fmt.Sprintf("/messages/r1/m%d", r.Intn(6*buildStep)), map[string]any{"sent": i})
		if _, err := p.query(bySent); err == nil {
			break
		}
	}
	if got, want := db.folder(t, "/messages/r1", bySent), db.folder(t, "/messages/r1", Filter{}); !reflect.DeepEqual(got, want) {
		t.Errorf("the index has %d cards, the folder %d", len(got), len(want))
	}
	db.sync()
	checkIndexes(t, db)
	db.shut(t)

	db = openTest(t, dir, Schema{"/users": {{"age"}}, "/messages/*": {}})
	checkIndexes(t, db)
	db.shut(t)
	db = openTest(t, dir, Schema{"/users": {{"age"}, {"city"}}, "/messages/*": {}})
	checkIndexes(t, db)
	db.shut(t)
}

func TestReopenDuringBuild(t *testing.T) {
	dir := t.TempDir()
	db := openTest(t, dir, Schema{"/users": {}})
	for i := range 3 * buildStep {
		if err := db.do("set", fmt.Sprintf("/users/%d", i), map[string]any{"age": i}, nil); err != nil {
			t.Fatal(err)
		}
	}
	db.shut(t)

	// Do what Open does, up to the first step, and stop there.
	schema := Schema{"/users": {{"age"}}}
	folders, _ := schema.folders()
	p, err := pebble.Open(dir, &pebble.Options{FormatMajorVersion: pebble.FormatNewest})
	if err != nil {
		t.Fatal(err)
	}
	half := &DB{pebble: p, folders: folders, batch: p.NewBatch()}
	if err := half.numberIndexes(); err != nil {
		t.Fatal(err)
	}
	half.build(folders[0], folders[0].indexes[0], "")
	half.flush()
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	db = openTest(t, dir, schema)
	defer db.shut(t)
	place, _ := db.place("/users")
	for {
		if _, err := place.query(Filter{Sort: "age"}); err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	db.sync()
	checkIndexes(t, db)
	if text, _ := get(db.pebble, "m/indexes"); !strings.Contains(text, `"ready":true`) {
		t.Errorf("the index isn't marked ready: %s", text)
	}
}

func TestIndexReadyAfterCommit(t *testing.T) {
	dir := t.TempDir()
	total := 4 * buildStep
	db := openTest(t, dir, Schema{"/users": {}, "/notes": {}})
	for i := range total {
		if err := db.do("set", fmt.Sprintf("/users/%d", i), map[string]any{"age": i}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5 {
		if err := db.do("set", fmt.Sprintf("/notes/%d", i), map[string]any{"title": fmt.Sprintf("n%d", i)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	db.shut(t)

	readReady := func() (map[string]bool, error) {
		text, err := get(db.pebble, "m/indexes")
		if err != nil {
			return nil, err
		}
		var records []indexRecord
		if err := json.Unmarshal([]byte(text), &records); err != nil {
			return nil, err
		}
		ready := make(map[string]bool, len(records))
		for _, r := range records {
			ready[r.Folder] = r.Ready
		}
		return ready, nil
	}

	db = openTest(t, dir, Schema{"/users": {{"age"}}, "/notes": {{"title"}}})
	defer db.shut(t)
	if ready, err := readReady(); err != nil || !ready["/notes"] {
		t.Fatalf("/notes ready on disk after Open: %v, err=%v", ready, err)
	}

	p, err := db.place("/users")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	failed := make(chan string, 8)
	for range 8 {
		wg.Go(func() {
			for {
				q, err := p.query(Filter{Sort: "age"})
				if err != nil {
					runtime.Gosched()
					continue
				}
				ready, err := readReady()
				if err != nil {
					failed <- fmt.Sprintf("read m/indexes: %v", err)
					return
				}
				if !ready["/users"] {
					failed <- fmt.Sprintf("indexed query succeeded before /users was ready on disk: %v", ready)
					return
				}
				cards, _, err := db.get(q)
				if err != nil {
					failed <- fmt.Sprintf("db.get: %v", err)
					return
				}
				if len(cards) != total {
					failed <- fmt.Sprintf("got %d cards, want %d", len(cards), total)
					return
				}
				return
			}
		})
	}
	wg.Wait()
	close(failed)
	for msg := range failed {
		t.Error(msg)
	}

	db.sync()
	ready, err := readReady()
	if err != nil || !ready["/users"] || !ready["/notes"] {
		t.Fatalf("final m/indexes ready state: %v, err=%v", ready, err)
	}
	checkIndexes(t, db)
}

// TestFolderGetsDeeper runs with cards in /notes, then with /notes/*, then goes back.
func TestFolderGetsDeeper(t *testing.T) {
	dir := t.TempDir()
	short, deep := Schema{"/notes": {{"title"}}}, Schema{"/notes/*": {{"title"}}}
	db := openTest(t, dir, short)
	db.must(t, "set", "/notes/leo", map[string]any{"title": "x", "text": "y"})
	db.shut(t)

	db = openTest(t, dir, deep)
	for _, desc := range []bool{false, true} {
		if got := db.folder(t, "/notes/leo", Filter{Desc: desc}); len(got) != 0 {
			t.Errorf("got %v from another schema", got)
		}
	}
	db.must(t, "set", "/notes/leo/title", map[string]any{"title": "z"})
	db.shut(t)

	db = openTest(t, dir, short)
	db.expect(t, "/notes/leo", `{"text":"y","title":{"title":"z"}}`)
	db.expect(t, "/notes/leo/title", `{"title":"z"}`)
	if got := db.folder(t, "/notes", Filter{Sort: "title"}); len(got) != 0 {
		t.Errorf("the index has %v", got)
	}
	db.must(t, "delete", "/notes/leo/title", nil)
	db.shut(t)

	db = openTest(t, dir, short)
	defer db.shut(t)
	db.expect(t, "/notes/leo", `{"text":"y"}`)
}

func TestLongTextIsNotIndexed(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	long := strings.Repeat("x", maxPath)
	db.must(t, "set", "/users/in", map[string]any{"city": long})
	db.must(t, "set", "/users/out", map[string]any{"city": long + "x"})
	if got := db.folder(t, "/users", Filter{Sort: "city"}); len(got) != 1 || got["in"] == nil {
		t.Errorf("got %d cards", len(got))
	}
	p, _ := db.place("/users")
	if _, err := p.query(Filter{Where: [][3]any{{"city", "==", long + "x"}}}); err == nil {
		t.Error("filtered on text that is too long for an index")
	}
	list := make([]int, 150000)
	db.must(t, "set", "/users/list", map[string]any{"city": list, "age": list, "online": list})
	began := time.Now()
	for i := range 100 {
		db.must(t, "set", "/users/list/n", i)
	}
	if d := time.Since(began); d > 2*time.Second {
		t.Errorf("saving next to a long list took %v", d)
	}
	many := slices.Repeat([][3]any{{"city", "==", long}}, 20000)
	began = time.Now()
	p.query(Filter{Where: many})
	if d := time.Since(began); d > 2*time.Second {
		t.Errorf("refusing a long filter took %v", d)
	}
}

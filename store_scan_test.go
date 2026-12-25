package main

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestFolderScanEdgeCases(t *testing.T) {
	db := openTest(t, t.TempDir(), Schema{"/notes": {{"title"}}, "/notes0": {}})
	defer db.shut(t)

	// Empty folder returns empty map in both directions.
	for _, desc := range []bool{false, true} {
		if got := db.folder(t, "/notes", Filter{Desc: desc}); len(got) != 0 {
			t.Fatalf("empty folder desc=%v: got %v", desc, got)
		}
	}

	// Names include bytes < '/' ('!', '-', '.', '\x01'), > '/' ('0', 'z'), and 0xff.
	names := []string{"\x01", "!", "a", "a!b", "a-b", "a.b", "a0", "z", "\xff", "\xff\xff"}
	want := map[string]card{}
	for i, name := range names {
		title := strconv.Itoa(i)
		db.must(t, "set", "/notes/"+name, map[string]any{"title": title, "meta": map[string]any{"n": i}})
		want[name] = card{"title": `"` + title + `"`, "meta/n": title}
	}
	// Sibling folder whose prefix starts at after("d/notes/") == "d/notes0".
	db.must(t, "set", "/notes0/leak", map[string]any{"title": "nope"})

	// Interleave stale keys without trailing '/' and a stale parent field inside card "a".
	for _, key := range []string{"d/notes/!", "d/notes/a", "d/notes/a-b", "d/notes/z"} {
		if err := db.pebble.Set([]byte(key), []byte(`"stale"`), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.pebble.Set([]byte("d/notes/a/meta"), []byte(`"old"`), nil); err != nil {
		t.Fatal(err)
	}

	// Pebble scans keys "d/notes/<name>/...", so bytes < '/' sort before "a/".
	sorted := slices.Clone(names)
	slices.SortFunc(sorted, func(a, b string) int { return strings.Compare(a+"/", b+"/") })
	rev := slices.Clone(sorted)
	slices.Reverse(rev)

	p, err := db.place("/notes")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		desc  bool
		order []string
	}{
		{false, sorted},
		{true, rev},
	} {
		q, err := p.query(Filter{Desc: tc.desc})
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := db.get(q)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("desc=%v: got %v, want %v", tc.desc, got, want)
		}
		for limit := 1; limit <= len(tc.order); limit++ {
			part := map[string]card{}
			for _, name := range tc.order[:limit] {
				part[name] = want[name]
			}
			q, err := p.query(Filter{Desc: tc.desc, Limit: limit})
			if err != nil {
				t.Fatal(err)
			}
			got, _, err := db.get(q)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, part) {
				t.Fatalf("desc=%v limit=%d: got %v, want %v", tc.desc, limit, got, part)
			}
		}
	}
}

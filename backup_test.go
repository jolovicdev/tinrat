package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestBackup(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	dir := filepath.Join(t.TempDir(), "backups")
	for _, name := range []string{"notes", "2026-01-01T00-00-00" + unfinished, "photos" + unfinished} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	for i := range 5 {
		db.must(t, "set", "/users/leo/age", i)
		if err := db.backup(dir, 3, now.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	want := []string{"2026-01-02T05-00-00", "2026-01-02T06-00-00", "2026-01-02T07-00-00", "notes", "photos" + unfinished}
	if !slices.Equal(names, want) {
		t.Fatalf("got %q, want %q", names, want)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(dir, want[1]), link); err != nil {
		t.Fatal(err)
	}
	for database, is := range map[string]bool{
		filepath.Join(dir, want[1]):            true,
		filepath.Join(dir, want[1]) + "/":      true,
		filepath.Join(dir, want[1], "a", "b"):  true,
		filepath.Join(dir, want[1]+unfinished): true,
		link:                                   true,
		filepath.Join(link, "missing"):         true,
		filepath.Join(dir, "notes"):            false,
		filepath.Join(t.TempDir(), want[1]):    false,
		filepath.Join(dir, "notes", "missing"): false,
	} {
		if inBackup(database, dir) != is {
			t.Errorf("%s is in a backup: %v", database, !is)
		}
	}

	copied := openTest(t, filepath.Join(dir, want[1]), testSchema)
	defer copied.shut(t)
	copied.expect(t, "/users/leo/age", "3")
}

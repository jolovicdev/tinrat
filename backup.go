package main

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

const (
	backupName = "2006-01-02T15-04-05"
	unfinished = ".unfinished"
)

// backup copies the database into a new folder in dir and deletes all but the newest copies.
// A copy only gets its real name once it is complete.
func (db *DB) backup(dir string, keep int, now time.Time) error {
	old, err := backupsIn(dir)
	if err != nil {
		return err
	}
	to := filepath.Join(dir, now.UTC().Format(backupName))
	if err := db.pebble.Checkpoint(to+unfinished, pebble.WithFlushedWAL()); err != nil {
		return err
	}
	if err := os.Rename(to+unfinished, to); err != nil {
		return err
	}
	for _, name := range old[:max(0, len(old)+1-keep)] {
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// inBackup reports whether the database is one of the backups or inside one, which would be deleted some day.
func inBackup(database, dir string) bool {
	path, err := filepath.Abs(database)
	if err != nil {
		return false
	}
	backups, err := os.Stat(dir)
	if err != nil {
		return false
	}
	for ; path != filepath.Dir(path); path = filepath.Dir(path) {
		// The database may not exist yet, but a folder above it can still be a link.
		if real, err := filepath.EvalSymlinks(path); err == nil {
			path = real
		}
		name := strings.TrimSuffix(filepath.Base(path), unfinished)
		if _, err := time.Parse(backupName, name); err != nil {
			continue
		}
		if parent, err := os.Stat(filepath.Dir(path)); err == nil && os.SameFile(parent, backups) {
			return true
		}
	}
	return false
}

// backupsIn lists the backups, oldest first, and clears away what a crash left unfinished.
// Anything with another kind of name isn't ours to touch.
func backupsIn(dir string) ([]string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir) // sorted by name, so by time
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		name, partial := strings.CutSuffix(e.Name(), unfinished)
		if _, err := time.Parse(backupName, name); err != nil || !e.IsDir() {
			continue
		}
		if !partial {
			names = append(names, name)
		} else if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return nil, err
		}
	}
	return names, nil
}

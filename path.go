package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

const maxPath = 1 << 10

// Schema lists the indexes of every folder. "*" in a folder matches any one name.
type Schema map[string][][]string

type folder struct {
	pattern string
	names   []string
	indexes []*index
}

// place is a path cut up by the schema. A path to a folder has no card, a path to a card has no field.
type place struct {
	*folder
	dir, card, field string
}

func (p place) cardPath() string { return p.dir + "/" + p.card }

func (p place) path() string {
	return strings.TrimRight(p.cardPath()+"/"+p.field, "/")
}

func (s Schema) folders() ([]*folder, error) {
	var all []*folder
	for _, pattern := range slices.Sorted(maps.Keys(s)) {
		names, err := split(pattern)
		if err != nil {
			return nil, err
		}
		f := &folder{pattern: pattern, names: names}
		for i, fields := range s[pattern] {
			if len(fields) == 0 {
				return nil, fmt.Errorf("%s has an index with no fields", pattern)
			}
			for j, field := range fields {
				if _, err := split("/" + field); err != nil {
					return nil, err
				}
				if slices.Contains(fields[:j], field) {
					return nil, fmt.Errorf("%s lists %s twice in one index", pattern, field)
				}
			}
			if slices.ContainsFunc(s[pattern][:i], func(other []string) bool { return slices.Equal(fields, other) }) {
				return nil, fmt.Errorf("%s lists the index %s twice", pattern, strings.Join(fields, ", "))
			}
			f.indexes = append(f.indexes, &index{fields: fields})
		}
		for _, other := range all {
			if overlap(f.names, other.names) {
				return nil, fmt.Errorf("%s and %s overlap", pattern, other.pattern)
			}
		}
		all = append(all, f)
	}
	return all, nil
}

// overlap reports whether some path lies in both folders.
func overlap(a, b []string) bool {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] && a[i] != "*" && b[i] != "*" {
			return false
		}
	}
	return true
}

func (f *folder) matches(names []string) bool {
	for i, name := range f.names {
		if name != "*" && name != names[i] {
			return false
		}
	}
	return true
}

func (db *DB) place(path string) (place, error) {
	names, err := split(path)
	if err != nil {
		return place{}, err
	}
	for _, f := range db.folders {
		n := len(f.names)
		if len(names) < n || !f.matches(names) {
			continue
		}
		p := place{folder: f, dir: "/" + strings.Join(names[:n], "/")}
		if len(names) > n {
			p.card = names[n]
			p.field = strings.Join(names[n+1:], "/")
		}
		return p, nil
	}
	return place{}, fmt.Errorf("no folder for %s", path)
}

func split(path string) ([]string, error) {
	if len(path) > maxPath {
		return nil, errPathSize
	}
	rest, ok := strings.CutPrefix(path, "/")
	if !ok {
		return nil, fmt.Errorf("path %q must start with /", path)
	}
	names := strings.Split(rest, "/")
	for _, name := range names {
		if err := checkName(name); err != nil {
			return nil, err
		}
	}
	return names, nil
}

func checkName(name string) error {
	if name == "" || strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("bad name %q", name)
	}
	return nil
}

package main

import (
	"strings"
	"testing"
)

func TestSchemaErrors(t *testing.T) {
	for name, s := range map[string]Schema{
		"no slash":         {"users": {}},
		"empty name":       {"/users/": {}},
		"root":             {"/": {}},
		"zero byte":        {"/a\x00": {}},
		"folder in a card": {"/users": {}, "/users/*/posts": {}},
		"folder as a card": {"/a": {}, "/a/b": {}},
		"star and name":    {"/a/*": {}, "/a/b": {}},
		"star first":       {"/*/x": {}, "/a": {}},
		"empty index":      {"/a": {{}}},
		"bad field":        {"/a": {{"x//y"}}},
		"field twice":      {"/a": {{"x", "x"}}},
		"index twice":      {"/a": {{"x", "y"}, {"x", "y"}}},
	} {
		if _, err := s.folders(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	ok := Schema{"/users": {{"city", "age"}, {"address/city"}}, "/messages/*": {{"sent"}}, "/a/*/x": {}, "/a/*/y": {}, "/private": {}}
	if _, err := ok.folders(); err != nil {
		t.Error(err)
	}
}

func TestPlace(t *testing.T) {
	folders, err := Schema{"/users": {}, "/messages/*": {}}.folders()
	if err != nil {
		t.Fatal(err)
	}
	db := &DB{folders: folders}
	for path, want := range map[string][3]string{
		"/users":                  {"/users"},
		"/users/leo":              {"/users", "leo"},
		"/users/leo/city":         {"/users", "leo", "city"},
		"/users/leo/address/city": {"/users", "leo", "address/city"},
		"/messages/r1":            {"/messages/r1"},
		"/messages/r1/m1/text":    {"/messages/r1", "m1", "text"},
	} {
		p, err := db.place(path)
		if err != nil {
			t.Error(err)
		} else if got := [3]string{p.dir, p.card, p.field}; got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		} else if p.path() != path {
			t.Errorf("%s came back as %s", path, p.path())
		}
	}
	for _, path := range []string{"", "users", "/", "/messages", "/nope", "/nope/a", "/*/a", "/users/", "/users//city", "/users/a\x00", "/users/" + strings.Repeat("a", maxPath)} {
		if p, err := db.place(path); err == nil {
			t.Errorf("%q: got %+v, want an error", path, p)
		}
	}
}

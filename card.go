package main

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"strings"
)

const (
	maxCard   = 1 << 20
	maxDepth  = 100 // a deeper card could be stored, but some clients couldn't read it
	fieldCost = 64
)

var (
	errCardSize = coded{code: "card-too-big", text: fmt.Sprintf("card is over %d bytes", maxCard)}
	errPathSize = fmt.Errorf("path is over %d bytes", maxPath)
)

// card maps each field to its JSON text. A nested value is a longer field name: address/city.
// Once a card is committed nobody changes it, so watchers can share it.
type card map[string]string

// size counts 64 bytes for every field, so that a card of tiny fields stays cheap to go through.
func (c card) size() int {
	n := 0
	for field, v := range c {
		n += fieldCost + len(field) + len(v)
	}
	return n
}

func (c card) MarshalJSON() ([]byte, error) { return json.Marshal(c.at("")) }

// at returns what is stored at field: one value, an object of everything below it, or nil.
func (c card) at(field string) any {
	if v, ok := c[field]; ok {
		return json.RawMessage(v)
	}
	if field != "" {
		field += "/"
	}
	root := map[string]any{}
	for f, v := range c {
		rest, ok := strings.CutPrefix(f, field)
		if !ok {
			continue
		}
		names := strings.Split(rest, "/")
		last := len(names) - 1
		node := root
		for _, name := range names[:last] {
			child, ok := node[name].(map[string]any)
			if !ok {
				child = map[string]any{}
				node[name] = child
			}
			node = child
		}
		node[names[last]] = json.RawMessage(v)
	}
	if len(root) == 0 {
		return nil
	}
	return root
}

// settle removes plain values that have fields below them. A changed schema can leave those on disk.
func (c card) settle() {
	for field := range c {
		for field != "" {
			field = parent(field)
			delete(c, field)
		}
	}
}

// part returns the card with only the field and what is below it.
func (c card) part(field string) card {
	p := card{}
	for f, v := range c {
		if f == field || strings.HasPrefix(f, field+"/") {
			p[f] = v
		}
	}
	return p
}

// edit is a set of fields to write. An empty text removes the field and everything below it.
type edit map[string]string

// edit spreads a JSON value over the fields it covers.
func (p place) edit(v any) (edit, error) {
	e := edit{}
	size := 0
	var walk func(field string, v any) error
	walk = func(field string, v any) error {
		object, ok := v.(map[string]any)
		if !ok {
			if deeper(v, maxDepth-1-strings.Count(field, "/")) {
				return fmt.Errorf("value is over %d levels deep", maxDepth)
			}
			var text []byte
			if v != nil {
				if field == "" {
					return errors.New("a card must be an object")
				}
				text, _ = jsonv2.Marshal(v, jsonv2.Deterministic(true)) // v came from JSON
			}
			if size += fieldCost + len(field) + len(text); size > maxCard {
				return errCardSize
			}
			e[field] = string(text)
			return nil
		}
		for name, v := range object {
			if err := checkName(name); err != nil {
				return err
			}
			path := name
			if field != "" {
				path = field + "/" + name
			}
			if len(p.cardPath())+1+len(path) > maxPath {
				return errPathSize
			}
			if err := walk(path, v); err != nil {
				return err
			}
		}
		return nil
	}
	return e, walk(p.field, v)
}

func deeper(v any, levels int) bool {
	if levels < 0 {
		return true
	}
	switch v := v.(type) {
	case []any:
		for _, v := range v {
			if deeper(v, levels-1) {
				return true
			}
		}
	case map[string]any:
		for _, v := range v {
			if deeper(v, levels-1) {
				return true
			}
		}
	}
	return false
}

func (c card) apply(e edit) {
	above := map[string]bool{} // fields that become objects, so can't stay plain values
	for field, v := range e {
		if v != "" {
			for field != "" {
				field = parent(field)
				above[field] = true
			}
		}
	}
	maps.DeleteFunc(c, func(field, _ string) bool {
		return above[field] || e.covers(field)
	})
	for field, v := range e {
		if v != "" {
			c[field] = v
		}
	}
}

// covers reports whether the edit names the field or anything above it.
func (e edit) covers(field string) bool {
	for {
		if _, ok := e[field]; ok || field == "" {
			return ok
		}
		field = parent(field)
	}
}

func parent(field string) string {
	return field[:max(0, strings.LastIndexByte(field, '/'))]
}

func decode(text string) any {
	var v any
	if text != "" {
		json.Unmarshal([]byte(text), &v)
	}
	return v
}

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// save is one set, update or delete in a batch.
type save struct {
	place
	do   string
	edit edit
}

// whole reports whether the save replaces a card, which keeps the fields that sessions hold.
func (s save) whole() bool { return s.do == "set" && s.field == "" }

// releases reports whether the save ends every hold on its path.
func (s save) releases() bool { return s.do != "update" && !s.whole() }

// expected is what a batch wants to find at a place before it saves anything.
type expected struct {
	place
	fields edit
}

func (c *conn) batch(a ask) error {
	if len(a.Saves) == 0 {
		return errors.New("no saves")
	}
	count, size := len(a.Saves)+len(a.Expect), 0
	if count > maxSaves {
		return fmt.Errorf("a batch can't have more than %d saves and expected values", maxSaves)
	}
	var saves []save
	var paths, released []string
	for _, raw := range a.Saves {
		var one ask
		if json.Unmarshal(raw, &one) != nil {
			return errors.New("bad message")
		}
		if one.Do != "set" && one.Do != "update" && one.Do != "delete" {
			return fmt.Errorf("a batch can't do %q", one.Do)
		}
		if one.WhileConnected || one.Expect != nil {
			return errors.New("a save in a batch can't have whileConnected or expect")
		}
		if verbose {
			say(c.token.User, "batch", one.Do, " ", one.Path)
		}
		p, err := c.db.place(one.Path)
		if err != nil {
			return err
		}
		if !allowed(c.token.Write, one.Path) {
			return notAllowed("write", one.Path)
		}
		e, err := one.edit(p)
		if err != nil {
			return fmt.Errorf("%s: %w", one.Path, err)
		}
		s := save{p, one.Do, e}
		saves = append(saves, s)
		paths = append(paths, one.Path+"/")
		if s.releases() {
			released = append(released, one.Path)
		}
		size += len(one.Value)
	}
	slices.Sort(paths)
	for i := 1; i < len(paths); i++ {
		if strings.HasPrefix(paths[i], paths[i-1]) {
			return fmt.Errorf("a batch can't save %s twice", strings.TrimSuffix(paths[i], "/"))
		}
	}
	var expect []expected
	for _, path := range slices.Sorted(maps.Keys(a.Expect)) {
		p, err := c.db.place(path)
		if err != nil {
			return err
		}
		if !allowed(c.token.Read, path) {
			return notAllowed("read", path)
		}
		e, err := ask{Do: "update", Path: path, Value: a.Expect[path]}.edit(p)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		maps.DeleteFunc(e, func(_, v string) bool { return v == "" }) // null is the same as nothing there
		expect = append(expect, expected{p, e})
		size += len(a.Expect[path])
	}

	c.out.countSave(count, size)
	c.db.requests <- request{
		from: c.link,
		do:   func() error { return c.db.saveAll(saves, expect) },
		done: func(rev uint64, err error) {
			c.out.countSave(-count, -size)
			if err != nil {
				c.out.reply(failure(a.ID, err))
				return
			}
			c.out.reply(message{ID: a.ID, OK: true, Rev: rev, Released: released})
		},
	}
	return nil
}

// found reports whether a stored value is the wanted one. Clients read -0 as 0, so they can't ask for it.
func found(stored, want string) bool { return stored == want || stored == "-0" && want == "0" }

// peek returns what is at a place. The writer shouldn't read a whole card for one field of it.
func (db *DB) peek(p place) card {
	path := p.cardPath()
	if p.field == "" {
		return db.load(p).new
	}
	if db.changes[path] != nil || db.cards[path] != nil {
		return db.load(p).new.part(p.field)
	}
	c, err := query{place: p, group: "d" + path + "/" + p.field + "/"}.readOne(db.pebble)
	if err != nil {
		die(err)
	}
	return c
}

// saveAll makes every save or none. No path is inside another one, so the holds can wait until all saves fit.
// The sessions remember those: a client that lost the reply would ask to restore them.
func (db *DB) saveAll(saves []save, expect []expected) (err error) {
	before := map[*change]card{}
	defer func() {
		if err != nil {
			for ch, c := range before {
				ch.new = c
			}
		}
	}()
	for _, x := range expect {
		if !maps.EqualFunc(db.peek(x.place), x.fields, found) {
			return coded{"unexpected", x.path() + " is not as expected", x.path()}
		}
	}
	edits := map[*change][]edit{}
	for _, s := range saves {
		ch := db.load(s.place)
		before[ch] = ch.new
		if !s.whole() {
			edits[ch] = append(edits[ch], s.edit)
		} else if err := db.replace(s.place, s.edit); err != nil {
			return fmt.Errorf("%s: %w", ch.cardPath(), err)
		}
	}
	for ch, all := range edits {
		if err := db.save(ch.place, all...); err != nil {
			return fmt.Errorf("%s: %w", ch.cardPath(), err)
		}
	}
	for _, s := range saves {
		if s.releases() {
			db.releaseBelow(s.place)
		}
	}
	return nil
}

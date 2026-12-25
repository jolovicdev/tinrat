package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

// joined is a client with a session.
func (db *DB) joined(t testing.TB, session string) *conn {
	t.Helper()
	c := &conn{server: &server{db: db}, out: newOutbox(), link: newLink("leo", session)}
	db.onWriter(func() { db.connect(c.link) })
	return c
}

func (c *conn) leave(t testing.TB) {
	t.Helper()
	c.db.onWriter(func() {
		if !c.link.cut {
			c.db.disconnect(c.link)
		}
	})
}

func (c *conn) hold(t testing.TB, path, value string) {
	t.Helper()
	p, err := c.db.place(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.save(ask{Do: "set", Path: path, Value: []byte(value), WhileConnected: true}, p); err != nil {
		t.Fatal(err)
	}
	if all, _ := c.out.take(); all[0].Error != "" {
		t.Fatal(all[0].Error)
	}
}

func TestPresence(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	const online = "/users/leo/online"
	db.must(t, "set", "/users/leo", map[string]any{"city": "Paris"})
	phone, laptop := db.joined(t, "phone"), db.joined(t, "laptop")
	phone.hold(t, online, "true")

	out := newOutbox()
	db.mustWatch(t, out, 1, "/users/leo", Filter{})
	out.next(t, `{"id":1,"rev":1,"value":{"city":"Paris","online":true}}`)
	laptop.hold(t, online, "true")
	out.quiet(t, db)

	phone.leave(t)
	time.Sleep(3 * grace)
	db.expect(t, online, "true")

	laptop.leave(t)
	time.Sleep(grace / 4)
	laptop = db.joined(t, "laptop")
	time.Sleep(3 * grace)
	db.expect(t, online, "true")
	out.quiet(t, db)

	laptop.leave(t)
	out.next(t, `{"id":1,"rev":1,"value":{"city":"Paris"}}`)
	db.sync()
	if len(db.sessions)+len(db.owners) != 0 {
		t.Errorf("%d sessions and %d owned fields left", len(db.sessions), len(db.owners))
	}
}

func TestReturningSessionCutsOldConnection(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	old := db.joined(t, "s")
	old.hold(t, "/users/leo/online", "true")
	db.joined(t, "s")

	p, _ := db.place("/users/leo/city")
	if err := old.save(ask{ID: 1, Do: "set", Value: []byte(`"Rome"`)}, p); err != nil {
		t.Fatal(err)
	}
	old.out.next(t, `{"id":1,"error":"the session moved to another connection"}`)
	old.leave(t)
	time.Sleep(3 * grace)
	db.expect(t, "/users/leo", `{"online":true}`)
}

func TestReplaceKeepsOwnedFields(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	c := db.joined(t, "s")
	c.hold(t, "/users/leo/online", "true")
	c.hold(t, "/users/leo/cursor", `{"x":1,"y":2}`)
	db.must(t, "set", "/users/leo/city", "Paris")
	db.must(t, "set", "/users/leo", map[string]any{"age": 25, "online": false, "cursor": map[string]any{"z": 1}})
	db.expect(t, "/users/leo", `{"age":25,"cursor":{"x":1,"y":2},"online":true}`)
	db.must(t, "set", "/users/leo", nil)
	db.expect(t, "/users/leo", `{"cursor":{"x":1,"y":2},"online":true}`)
	db.must(t, "delete", "/users/leo", nil)
	db.expect(t, "/users/leo", `null`)
}

func TestRestartDropsOwnedFields(t *testing.T) {
	dir := t.TempDir()
	db := openTest(t, dir, testSchema)
	db.must(t, "set", "/users/leo", map[string]any{"city": "Paris"})
	a, b := db.joined(t, "a"), db.joined(t, "b")
	a.hold(t, "/users/leo/online", "true")
	b.hold(t, "/users/leo/online", "true")
	b.hold(t, "/users/bob/cursor", `{"x":1}`)
	db.shut(t)

	db = openTest(t, dir, testSchema)
	defer db.shut(t)
	db.expect(t, "/users/leo", `{"city":"Paris"}`)
	db.expect(t, "/users/bob", `null`)
	checkIndexes(t, db)
	owners, err := db.pebble.NewIter(&pebble.IterOptions{LowerBound: []byte("o/"), UpperBound: []byte("o0")})
	if err != nil {
		t.Fatal(err)
	}
	defer owners.Close()
	if owners.First() {
		t.Errorf("%s is still there", owners.Key())
	}
}

func TestNestedOwners(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	outer, inner := db.joined(t, "outer"), db.joined(t, "inner")
	outer.hold(t, "/users/leo/cursor", `{"x":1}`)
	inner.hold(t, "/users/leo/cursor/y", `2`)
	outer.hold(t, "/users/bob/cursor", `{"x":1,"y":2}`)
	inner.hold(t, "/users/bob/cursor/y", `2`)
	outer.leave(t)
	time.Sleep(3 * grace)
	db.expect(t, "/users/leo", `{"cursor":{"y":2}}`)
	db.expect(t, "/users/bob", `{"cursor":{"y":2}}`)

	outer = db.joined(t, "outer")
	outer.hold(t, "/users/bob/cursor", `{"x":1,"y":2}`)
	inner.leave(t)
	time.Sleep(3 * grace)
	db.expect(t, "/users/leo", `null`)
	db.expect(t, "/users/bob", `{"cursor":{"x":1,"y":2}}`)
}

// request sends one save over the client's connection and waits for it.
func (c *conn) request(t testing.TB, a ask) {
	t.Helper()
	p, err := c.db.place(a.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.save(a, p); err != nil {
		t.Fatal(err)
	}
	if all, _ := c.out.take(); all[0].Error != "" {
		t.Fatal(all[0].Error)
	}
}

func TestSavesThatEndAHold(t *testing.T) {
	const field = "/users/leo/status/text"
	for _, first := range []ask{
		{Do: "delete", Path: field},
		{Do: "delete", Path: "/users/leo"},
		{Do: "delete", Path: "/users"},
		{Do: "set", Path: field, Value: []byte("1")},
		{Do: "set", Path: "/users/leo/status", Value: []byte("1")},
	} {
		for _, who := range []string{"owner", "somebody else"} {
			db := openTest(t, t.TempDir(), testSchema)
			owner := db.joined(t, "owner")
			owner.hold(t, field, `"away"`)
			c := owner
			if who != "owner" {
				c = db.joined(t, who)
			}
			c.request(t, first)
			if len(db.owners) != 0 {
				t.Errorf("%s %s by %s left %v", first.Do, first.Path, who, db.owners)
			}
			if set := db.sessions[c.link.session].set; len(set) != 0 {
				t.Errorf("%s %s left %v in its own session", first.Do, first.Path, set)
			}
			c.request(t, ask{Do: "set", Path: "/users/leo", Value: []byte(`{"status":{"text":"for good"}}`)})
			owner.leave(t)
			time.Sleep(3 * grace)
			db.expect(t, field, `"for good"`)
			db.shut(t)
		}
	}
}

func TestRestoreSetsOnlyWhatWasLost(t *testing.T) {
	const online = "/users/leo/online"
	restore := ask{Do: "set", Path: online, Value: []byte("true"), WhileConnected: true, Restore: true}
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	c := db.joined(t, "s")
	c.hold(t, online, "true")
	db.must(t, "update", online, "away")
	c = db.joined(t, "s")
	c.request(t, restore)
	db.expect(t, online, `"away"`)

	c.leave(t)
	time.Sleep(3 * grace)
	db.expect(t, online, `null`)
	c = db.joined(t, "s")
	c.request(t, restore)
	db.expect(t, online, `true`)

	db.must(t, "delete", online, nil)
	c = db.joined(t, "s")
	c.request(t, restore)
	db.expect(t, online, `null`)

	db.must(t, "set", online, "for good")
	db.joined(t, "another").request(t, restore)
	db.expect(t, online, `"for good"`)
	db.must(t, "delete", online, nil)
	db.joined(t, "another").request(t, restore)
	db.expect(t, online, `null`)
}

func TestRestoreNextToOtherValues(t *testing.T) {
	for _, tt := range []struct{ name, holder, path, value, want, later string }{
		{"lasting value above", "", "/users/leo/status", `"for good"`, `{"status":"for good"}`, `{"status":"for good"}`},
		{"lasting value below", "", "/users/leo/status/text/x", `1`, `{"status":{"text":{"x":1}}}`, `{"status":{"text":{"x":1}}}`},
		{"same field, other session", "b", "/users/leo/status/text", `"new"`, `{"status":{"text":"new"}}`, `{"status":{"text":"new"}}`},
		{"own field above", "a", "/users/leo/status", `{"text":"x","n":1}`, `{"status":{"n":1,"text":"away"}}`, `null`},
	} {
		db := openTest(t, t.TempDir(), testSchema)
		a := db.joined(t, "a")
		if tt.holder == "" {
			p, _ := db.place(tt.path)
			c := &conn{server: a.server, out: newOutbox()}
			if err := c.save(ask{Do: "set", Path: tt.path, Value: []byte(tt.value)}, p); err != nil {
				t.Fatal(err)
			}
		} else if tt.holder == "a" {
			a.hold(t, tt.path, tt.value)
		} else {
			db.joined(t, tt.holder).hold(t, tt.path, tt.value)
		}
		a.request(t, ask{Do: "set", Path: "/users/leo/status/text", Value: []byte(`"away"`), WhileConnected: true, Restore: true})
		db.expect(t, "/users/leo", tt.want)
		a.leave(t)
		time.Sleep(3 * grace)
		db.expect(t, "/users/leo", tt.later)
		db.shut(t)
	}
}

func TestRestoreInAnyOrder(t *testing.T) {
	outer := ask{Do: "set", Path: "/users/leo/cursor", Value: []byte(`{"x":1,"y":1}`), WhileConnected: true, Restore: true}
	inner := ask{Do: "set", Path: "/users/leo/cursor/y", Value: []byte(`2`), WhileConnected: true, Restore: true}
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	a, b := db.joined(t, "a"), db.joined(t, "b")
	b.request(t, inner)
	a.request(t, outer)
	db.expect(t, "/users/leo", `{"cursor":{"x":1,"y":2}}`)
}

func TestTooManyHolds(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	c := db.joined(t, "s")
	for i := range maxHolds {
		c.hold(t, fmt.Sprintf("/private/a/f%d", i), "1")
	}
	c.hold(t, "/private/a/f0", "2")
	p, _ := db.place("/private/a/another")
	if err := c.save(ask{ID: 1, Do: "set", Value: []byte("1"), WhileConnected: true}, p); err != nil {
		t.Fatal(err)
	}
	c.out.next(t, `{"id":1,"error":"a session can't hold more than 1000 fields","code":"too-many"}`)
	c.request(t, ask{Do: "delete", Path: "/private/a/f0"})
	c.hold(t, "/private/a/another", "1")

	db.must(t, "delete", "/private/a", nil)
	c.hold(t, "/private/b/n", "1")
}

func TestUsersCantTakeSessions(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	leo := db.joined(t, "s")
	leo.hold(t, "/users/leo/online", "true")
	bob := &conn{server: leo.server, out: newOutbox(), link: newLink("bob", "s")}
	db.onWriter(func() { db.connect(bob.link) })
	leo.request(t, ask{Do: "set", Path: "/users/leo/city", Value: []byte(`"Rome"`)})
	bob.leave(t)
	time.Sleep(3 * grace)
	db.expect(t, "/users/leo", `{"city":"Rome","online":true}`)

	if a, b := newLink("a:b", "c"), newLink("a", "b:c"); a.session == b.session {
		t.Error("two users share a session name")
	}
	if name := newLink("a/b\x00", "c").session; checkName(name) != nil {
		t.Errorf("%q can't be part of a key", name)
	}
}

func TestOldTimerLeavesNewerConnection(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	c := db.joined(t, "s")
	c.hold(t, "/users/leo/online", "true")
	c.leave(t)
	busy := make(chan struct{})
	db.requests <- request{do: func() error { <-busy; return nil }}
	again := newLink("leo", "s")
	db.requests <- request{do: func() error { db.connect(again); db.disconnect(again); return nil }}
	time.Sleep(3 * grace / 2)
	close(busy)
	time.Sleep(grace / 2)
	db.expect(t, "/users/leo/online", "true")
	time.Sleep(grace)
	db.expect(t, "/users/leo/online", "null")
}

func TestOwnedFieldsGoWithoutTheirFolder(t *testing.T) {
	for _, without := range []Schema{{}, {"/users/*": {}}, {"/users/*/*": {}}} {
		dir := t.TempDir()
		db := openTest(t, dir, testSchema)
		db.must(t, "set", "/users/leo/online2", true)
		c := db.joined(t, "s")
		c.hold(t, "/users/leo/online", "true")
		c.hold(t, "/users/leo/cursor", `{"x":1}`)
		db.shut(t)
		openTest(t, dir, without).shut(t)
		db = openTest(t, dir, testSchema)
		db.expect(t, "/users/leo", `{"online2":true}`)
		db.shut(t)
	}
}

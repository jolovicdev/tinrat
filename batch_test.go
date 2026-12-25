package main

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// member is a client that may read and write everything.
func member(t *testing.T, db *DB, session string) testConn {
	t.Helper()
	c := dial(t, db)
	token := signed(Token{User: "leo", Read: []string{"/"}, Write: []string{"/"}, Expires: time.Now().Add(time.Hour)})
	c.send(`{"id":1,"do":"hello","token":"` + token + `","session":"` + session + `"}`)
	if _, _, err := c.ws.Read(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestBatch(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	c, watcher := member(t, db, "s"), member(t, db, "w")
	watcher.send(`{"id":2,"do":"watch","path":"/users"}`)
	watcher.want(`{"id":2,"rev":2,"result":{}}`)

	c.send(`{"id":3,"do":"batch","saves":[
		{"do":"set","path":"/users/leo","value":{"city":"Paris","age":25}},
		{"do":"set","path":"/users/kim/address/zip","value":7},
		{"do":"update","path":"/private/n","value":{"x":1,"y":2}}]}`)
	c.want(`{"id":3,"ok":true,"rev":3,"released":["/users/kim/address/zip"]}`)
	watcher.want(`{"id":2,"rev":3,"cards":{"kim":{"address":{"zip":7}},"leo":{"age":25,"city":"Paris"}}}`)

	c.send(`{"id":4,"do":"batch","expect":{"/users/leo":{"age":25,"city":"Paris"},"/users/kim/address":{"zip":7},"/users/kim/age":null,"/users/bob":null,"/private/n/x":1},"saves":[
		{"do":"delete","path":"/users/leo"},
		{"do":"update","path":"/users/kim/address","value":{"zip":null,"street":"Main"}},
		{"do":"delete","path":"/private/n/x"},
		{"do":"set","path":"/private/n/y","value":3}]}`)
	c.want(`{"id":4,"ok":true,"rev":4,"released":["/users/leo","/private/n/x","/private/n/y"]}`)
	watcher.want(`{"id":2,"rev":4,"cards":{"kim":{"address":{"street":"Main"}}},"gone":["leo"]}`)
	db.expect(t, "/private/n", `{"y":3}`)
	checkIndexes(t, db)
}

func TestBatchExpect(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	db.must(t, "set", "/users/leo", map[string]any{"city": "Paris", "tags": []int{1, 2}, "address": map[string]any{"zip": 7}})
	db.must(t, "set", "/users/leo/age", json.RawMessage(`-0.0`))
	c := member(t, db, "s")
	for _, tt := range []struct {
		path, value string
		holds       bool
	}{
		{"/users/leo", `{"tags":[1,2.0],"city":"Paris","age":0,"address":{"zip":7}}`, true},
		{"/users/leo", `{"tags":[1,2.0],"city":"Paris","age":-0.0,"address":{"zip":7},"phone":null,"home":{}}`, true},
		{"/users/leo", `{"tags":[1,2],"city":"Paris","age":0}`, false},
		{"/users/leo", `null`, false},
		{"/users/leo", `{}`, false},
		{"/users/leo/age", `0`, true},
		{"/users/leo/age", `false`, false},
		{"/users/leo/age", `"0"`, false},
		{"/users/leo/age", `null`, false},
		{"/users/leo/tags", `[2,1]`, false},
		{"/users/leo/address", `{"zip":7}`, true},
		{"/users/leo/address", `{"zip":7,"street":"Main"}`, false},
		{"/users/leo/address", `{}`, false},
		{"/users/leo/address", `7`, false},
		{"/users/leo/addres", `null`, true},
		{"/users/leo/city/part", `null`, true},
		{"/users/bob", `null`, true},
		{"/users/bob", `{}`, true},
		{"/users/bob", `{"age":1}`, false},
	} {
		c.send(`{"id":2,"do":"batch","saves":[{"do":"delete","path":"/private/none"}],"expect":{"` + tt.path + `":` + tt.value + `}}`)
		if tt.holds {
			c.want(`{"id":2,"ok":true,"rev":4,"released":["/private/none"]}`)
		} else {
			c.want(`{"id":2,"error":"` + tt.path + ` is not as expected","code":"unexpected","path":"` + tt.path + `"}`)
		}
	}
}

func TestBadBatches(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	c := dial(t, db)
	c.send(`{"id":1,"do":"hello","token":"` + signed(Token{User: "leo", Read: []string{"/users"}, Write: []string{"/users/leo", "/users/kim", "/messages"}, Expires: time.Now().Add(time.Hour)}) + `"}`)
	c.want(`{"id":1,"ok":true,"rev":2,"user":"leo"}`)
	const good = `{"do":"set","path":"/users/leo","value":{"age":1}}`
	for _, tt := range [][2]string{
		{`"saves":[` + good + `,{"do":"set","path":"/users/bob","value":{}}]`, `not allowed to write /users/bob","code":"not-allowed`},
		{`"saves":[` + good + `],"expect":{"/messages/r1/a":null}`, `not allowed to read /messages/r1/a","code":"not-allowed`},
		{`"saves":[` + good + `],"expect":{"/users":null}`, "/users: /users is a folder, not a card"},
		{`"saves":[` + good + `],"expect":{"/users/leo":5}`, "/users/leo: a card must be an object"},
		{`"saves":[` + good + `],"expect":{"expect":{}}`, `path \"expect\" must start with /`},
		{`"saves":[` + good + `,{"do":"delete","path":"/messages/r1"}]`, "/messages/r1: /messages/r1 is a folder, not a card"},
		{`"saves":[` + good + `,{"do":"get","path":"/users/kim"}]`, `a batch can't do \"get\"`},
		{`"saves":[` + good + `,{"do":"set","path":"/users/kim"}]`, "/users/kim: no value"},
		{`"saves":[` + good + `,{"do":"set","path":"/users/kim/online","value":true,"whileConnected":true}]`, "a save in a batch can't have whileConnected or expect"},
		{`"saves":[` + good + `,{"do":"delete","path":"/users/leo/age"}]`, "a batch can't save /users/leo/age twice"},
		{`"saves":[{"do":"delete","path":"/users/leo/a/b"},{"do":"delete","path":"/users/leo/a!"},{"do":"delete","path":"/users/leo/a"}]`, "a batch can't save /users/leo/a/b twice"},
		{`"saves":[` + good + strings.Repeat(","+good, maxSaves) + `]`, "a batch can't have more than 100 saves and expected values"},
		{`"save":[` + good + `]`, "no saves"},
		{`"saves":[],"expect":{"/users/leo":null}`, "no saves"},
		{`"saves":[` + good + `,7]`, "bad message"},
		{`"saves":[` + good + `,null]`, `a batch can't do \"\"`},
	} {
		c.send(`{"id":2,"do":"batch",` + tt[0] + `}`)
		c.want(`{"id":2,"error":"` + tt[1] + `"}`)
	}
	c.send(`{"id":3,"do":"set","path":"/users/leo","value":{},"expect":{"/users/leo":null}}`)
	c.want(`{"id":3,"error":"expect only works in a batch"}`)
	c.send(`{"id":4,"do":"get","path":"/users"}`)
	c.want(`{"id":4,"rev":2,"result":{}}`)
}

// TestBatchSavesNothing fails a batch at its last save, between other saves that go to disk together with it.
func TestBatchSavesNothing(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	big := `"` + strings.Repeat("x", 600_000) + `"`
	db.must(t, "set", "/private/big", map[string]any{"a": strings.Repeat("x", 600_000)})
	c := member(t, db, "s")
	c.send(`{"id":2,"do":"set","path":"/users/leo/online","value":true,"whileConnected":true}`)
	c.want(`{"id":2,"ok":true,"rev":4}`)

	busy := make(chan struct{})
	db.requests <- request{do: func() error { <-busy; return nil }}
	c.send(`{"id":3,"do":"set","path":"/users/leo/city","value":"Paris"}`)
	c.send(`{"id":4,"do":"batch","saves":[
		{"do":"set","path":"/users/leo/city","value":"Rome"},
		{"do":"delete","path":"/users/leo/online"},
		{"do":"set","path":"/users/leo/age","value":1},
		{"do":"set","path":"/users/kim","value":{"age":1}},
		{"do":"set","path":"/private/big/b","value":` + big + `}]}`)
	c.send(`{"id":7,"do":"batch","saves":[{"do":"set","path":"/private/big/b","value":` + big + `},{"do":"delete","path":"/private/big/a"}]}`)
	c.send(`{"id":5,"do":"batch","saves":[{"do":"set","path":"/users/kim","value":{"age":2}}],"expect":{"/users/kim":null,"/users/leo":{"city":"Paris","online":true}}}`)
	c.send(`{"id":6,"do":"batch","saves":[{"do":"set","path":"/users/kim","value":{"age":3}}],"expect":{"/users/kim":null}}`)
	for len(db.requests) < 5 {
		time.Sleep(time.Millisecond)
	}
	close(busy)
	c.want(`{"id":3,"ok":true,"rev":5}`)
	c.want(`{"id":4,"error":"/private/big: card is over 1048576 bytes","code":"card-too-big"}`)
	c.want(`{"id":7,"ok":true,"rev":5,"released":["/private/big/b","/private/big/a"]}`)
	c.want(`{"id":5,"ok":true,"rev":5}`)
	c.want(`{"id":6,"error":"/users/kim is not as expected","code":"unexpected","path":"/users/kim"}`)
	db.expect(t, "/users/kim", `{"age":2}`)
	db.expect(t, "/users/leo", `{"city":"Paris","online":true}`)
	checkIndexes(t, db)

	// The session still holds what the failed batch would have deleted.
	c.ws.CloseNow()
	time.Sleep(3 * grace)
	db.expect(t, "/users/leo", `{"city":"Paris"}`)
}

func TestBatchEndsHolds(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	c := member(t, db, "s")
	for i, path := range []string{"/users/leo/online", "/users/kim/online", "/users/bob/online", "/users/eve/online"} {
		c.send(fmt.Sprintf(`{"id":2,"do":"set","path":"%s","value":true,"whileConnected":true}`, path))
		c.want(fmt.Sprintf(`{"id":2,"ok":true,"rev":%d}`, i+3))
	}
	c.send(`{"id":3,"do":"batch","saves":[
		{"do":"set","path":"/users/leo","value":{"age":1,"online":"no"}},
		{"do":"set","path":"/users/kim/online","value":"always"},
		{"do":"update","path":"/users/bob","value":{"online":"away"}},
		{"do":"delete","path":"/users/eve"}]}`)
	c.want(`{"id":3,"ok":true,"rev":7,"released":["/users/kim/online","/users/eve"]}`)
	c.send(`{"id":4,"do":"get","path":"/users"}`)
	c.want(`{"id":4,"rev":7,"result":{"bob":{"online":"away"},"kim":{"online":"always"},"leo":{"age":1,"online":true}}}`)
	// A client that didn't get the reply still thinks that it holds eve's field.
	c.send(`{"id":5,"do":"set","path":"/users/eve/online","value":true,"whileConnected":true,"restore":true}`)
	c.want(`{"id":5,"ok":true,"rev":7}`)
	db.expect(t, "/users/eve", "null")
	c.ws.CloseNow()
	time.Sleep(3 * grace)
	db.expect(t, "/users/bob", `null`)
	db.expect(t, "/users/kim", `{"online":"always"}`)
	db.expect(t, "/users/leo", `{"age":1}`)
	if len(db.sessions)+len(db.owners) != 0 {
		t.Errorf("%d sessions and %d owned fields left", len(db.sessions), len(db.owners))
	}
}

// TestTransfers moves money between accounts from many clients at once. Every read adds up all of it.
func TestTransfers(t *testing.T) {
	const accounts, clients, transfers = 4, 8, 50
	db := openTest(t, t.TempDir(), testSchema)
	for i := range accounts {
		db.must(t, "set", fmt.Sprintf("/private/%d", i), map[string]any{"money": 100, "count": 0})
	}
	read := func(c testConn, id int) (balances [accounts]int) {
		c.send(fmt.Sprintf(`{"id":%d,"do":"get","path":"/private"}`, id))
		_, raw, err := c.ws.Read(context.Background())
		var m struct {
			Result map[string]struct{ Money int }
		}
		if err != nil || json.Unmarshal(raw, &m) != nil {
			t.Errorf("got %s, %v", raw, err)
			return
		}
		sum := 0
		for i := range accounts {
			balances[i] = m.Result[fmt.Sprint(i)].Money
			sum += balances[i]
		}
		if sum != 100*accounts {
			t.Errorf("somebody saw half a transfer: %v", balances)
		}
		return balances
	}
	var retries atomic.Int64
	var wg sync.WaitGroup
	for n := range clients {
		c := member(t, db, fmt.Sprint(n))
		wg.Go(func() {
			for i := range transfers {
				from, to := (n+i)%accounts, (n+2*i+1)%accounts
				if from == to {
					continue
				}
				for ; ; retries.Add(1) {
					b := read(c, 2)
					c.send(fmt.Sprintf(`{"id":3,"do":"batch","expect":{"/private/%d/money":%d,"/private/%d/money":%d},"saves":[
						{"do":"update","path":"/private/%[1]d","value":{"money":%[5]d}},{"do":"update","path":"/private/%[3]d","value":{"money":%[6]d}}]}`,
						from, b[from], to, b[to], b[from]-1, b[to]+1))
					_, raw, err := c.ws.Read(context.Background())
					if err != nil {
						t.Error(err)
						return
					}
					if strings.Contains(string(raw), `"ok":true`) {
						break
					}
					if !strings.Contains(string(raw), `"code":"unexpected"`) {
						t.Errorf("got %s", raw)
						return
					}
				}
			}
		})
	}
	wg.Wait()
	want := [accounts]int{100, 100, 100, 100}
	for n := range clients {
		for i := range transfers {
			if from, to := (n+i)%accounts, (n+2*i+1)%accounts; from != to {
				want[from]--
				want[to]++
			}
		}
	}
	if got := read(member(t, db, "last"), 2); got != want {
		t.Errorf("got %v, want %v", got, want)
	}
	if retries.Load() == 0 {
		t.Error("no two transfers ever met, so this tested nothing")
	}
}

// TestExpectOneField makes sure that the writer doesn't read whole cards for it.
func TestExpectOneField(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	db.fill(t, 1)
	db.must(t, "set", "/private/0/n", 1)
	db.onWriter(func() { clear(db.cards); db.cached = 0 })
	c := member(t, db, "s")
	c.send(`{"id":2,"do":"batch","saves":[{"do":"set","path":"/users/leo/age","value":1}],"expect":{"/private/0/n":1,"/private/0/m":null}}`)
	c.want(`{"id":2,"ok":true,"rev":5,"released":["/users/leo/age"]}`)
	db.onWriter(func() {
		if db.cached > 1000 {
			t.Errorf("read %d bytes", db.cached)
		}
	})
}

// TestHugeBatch sends as many saves as fit in a message.
func TestHugeBatch(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	c := member(t, db, "s")
	text := `{"id":1,"do":"batch","saves":[0` + strings.Repeat(",0", 1_000_000) + `]}`
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	c.send(text)
	c.want(`{"id":1,"error":"a batch can't have more than 100 saves and expected values"}`)
	runtime.ReadMemStats(&after)
	if mb := (after.TotalAlloc - before.TotalAlloc) >> 20; mb > 300 {
		t.Errorf("used %d MB to read a message of %d MB", mb, len(text)>>20)
	}
}

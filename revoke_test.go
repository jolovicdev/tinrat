package main

import (
	"context"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// closed waits until the server hangs up.
func (c testConn) closed() {
	c.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, got, err := c.ws.Read(ctx); err == nil || ctx.Err() != nil {
		c.Fatalf("got %s, %v", got, err)
	}
}

func TestRevoke(t *testing.T) {
	dir := t.TempDir()
	db := openTest(t, dir, testSchema)
	now := time.Now().Truncate(time.Second)
	hello := func(user string, expires time.Time) string {
		return `{"id":1,"do":"hello","token":"` + signed(Token{User: user, Read: []string{"/"}, Expires: expires}) + `"}`
	}
	const expired = `"error":"token expired","code":"token-expired"}`
	old, new := hello("leo", now.Add(time.Minute)), hello("leo", now.Add(time.Minute+time.Second))
	leo, kim, idle := dial(t, db), dial(t, db), dial(t, db)
	leo.send(old)
	leo.want(`{"id":1,"ok":true,"rev":2,"user":"leo"}`)
	idle.send(old)
	idle.want(`{"id":1,"ok":true,"rev":2,"user":"leo"}`)
	kim.send(hello("kim", now.Add(time.Minute)))
	kim.want(`{"id":1,"ok":true,"rev":2,"user":"kim"}`)
	for _, c := range []testConn{leo, kim} {
		c.send(`{"id":2,"do":"watch","path":"/users"}`)
		c.want(`{"id":2,"rev":2,"result":{}}`)
	}

	post := func(user, until, site string) int {
		r := httptest.NewRequest("POST", "/revoke", strings.NewReader(url.Values{"user": {user}, "until": {until}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", site)
		w := httptest.NewRecorder()
		db.admin(w, r)
		return w.Code
	}
	until := now.Add(time.Minute).Format(time.RFC3339)
	w := httptest.NewRecorder()
	db.admin(w, httptest.NewRequest("GET", "/revoke?user=leo&until="+url.QueryEscape(until), nil))
	for i, got := range []int{w.Code, post("", until, ""), post("leo", "soon", ""), post("leo", until, "cross-site")} {
		if want := []int{400, 400, 400, 403}[i]; got != want {
			t.Errorf("bad request %d gives %d, want %d", i, got, want)
		}
	}
	leo.send(`{"id":3,"do":"get","path":"/users/leo"}`)
	leo.want(`{"id":3,"rev":2,"value":null}`)

	if code := post("leo", until, ""); code != 200 {
		t.Fatalf("got %d", code)
	}
	leo.want(`{"id":2,` + expired)
	idle.send(`{"id":3,"do":"get","path":"/users/leo"}`)
	idle.want(`{"id":3,` + expired)
	leo.send(old)
	leo.want(`{"id":1,` + expired)
	leo.send(new)
	leo.want(`{"id":1,"ok":true,"rev":3,"user":"leo"}`)
	leo.send(`{"id":2,"do":"watch","path":"/users"}`)
	leo.want(`{"id":2,"rev":3,"result":{}}`)
	// An earlier time brings nothing back, and a token that goes on keeps its watches.
	if code := post("leo", now.Add(time.Second).Format(time.RFC3339), ""); code != 200 {
		t.Fatalf("got %d", code)
	}
	idle.send(old)
	idle.want(`{"id":1,` + expired)
	db.revoke("leo", now.Add(time.Minute+time.Millisecond))
	leo.send(`{"id":3,"do":"get","path":"/users/leo"}`)
	leo.want(`{"id":3,"rev":4,"value":null}`)
	db.must(t, "set", "/users/leo/age", 1)
	kim.want(`{"id":2,"rev":5,"cards":{"leo":{"age":1}}}`)
	leo.want(`{"id":2,"rev":5,"cards":{"leo":{"age":1}}}`)
	idle.closed()

	for _, c := range []testConn{leo, kim} {
		c.ws.CloseNow()
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		db.logins.mu.Lock()
		left := len(db.logins.conns)
		db.logins.mu.Unlock()
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d users are still connected", left)
		}
	}
	db.revoke("ann", now.Add(-time.Hour))
	db.shut(t)

	db = openTest(t, dir, testSchema)
	leo = dial(t, db)
	leo.send(old)
	leo.want(`{"id":1,` + expired)
	if _, ok := db.logins.revoked["ann"]; ok {
		t.Error("kept what is out of date")
	}
}

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const testSecret = "test secret"

func init() { pingEvery, grace, helloTime = 3*time.Second, 100*time.Millisecond, 2*time.Second }

func signed(t Token) string {
	text, _ := json.Marshal(t)
	body := base64.RawURLEncoding.EncodeToString(text)
	return body + "." + base64.RawURLEncoding.EncodeToString(sign([]byte(testSecret), body))
}

func TestToken(t *testing.T) {
	want := Token{User: "leo", Read: []string{"/users"}, Expires: time.Now().Add(time.Hour)}
	good := signed(want)
	if got, err := parseToken([]byte(testSecret), good); err != nil || got.User != "leo" || got.Read[0] != "/users" {
		t.Errorf("got %+v, %v", got, err)
	}
	body, sum, _ := strings.Cut(good, ".")
	other, _, _ := strings.Cut(signed(Token{User: "bob"}), ".")
	for _, bad := range []string{"", ".", body, body + ".", other + "." + sum, good + "A", signed(Token{Read: []string{"/"}})} {
		if _, err := parseToken([]byte(testSecret), bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, err := parseToken([]byte("another secret"), good); err == nil {
		t.Error("accepted a token signed with another secret")
	}
}

func TestAllowed(t *testing.T) {
	for _, tt := range []struct {
		allowed, path string
		want          bool
	}{
		{"/users/leo", "/users/leo", true},
		{"/users/leo", "/users/leo/city", true},
		{"/users/leo", "/users/leo2", false},
		{"/users/leo", "/users", false},
		{"/users/", "/users/leo", true},
		{"/", "/users", true},
		{"", "/users", false},
		{"users", "/users", false},
	} {
		if got := allowed([]string{tt.allowed}, tt.path); got != tt.want {
			t.Errorf("%q covers %q: got %v", tt.allowed, tt.path, got)
		}
	}
}

type testConn struct {
	*testing.T
	ws *websocket.Conn
}

func dial(t *testing.T, db *DB) testConn {
	s := httptest.NewServer(&server{db, []byte(testSecret)})
	ws, _, err := websocket.Dial(context.Background(), s.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow(); s.Close() })
	return testConn{t, ws}
}

func (c testConn) send(text string) {
	c.Helper()
	if err := c.ws.Write(context.Background(), websocket.MessageText, []byte(text)); err != nil {
		c.Fatal(err)
	}
}

var expiresIn = regexp.MustCompile(`,"expiresIn":\d+`)

func (c testConn) want(text string) {
	c.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, got, err := c.ws.Read(ctx)
	if err != nil {
		c.Fatalf("got %v, want %s", err, text)
	}
	got = expiresIn.ReplaceAll(got, nil)
	if string(got) != text {
		c.Fatalf("\n got %s\nwant %s", got, text)
	}
}

func TestProtocol(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	c := dial(t, db)
	c.send(`{"id":1,"do":"get","path":"/users"}`)
	c.want(`{"id":1,"error":"say hello first"}`)
	c.send(`{"id":2,"do":"hello","token":"x.y"}`)
	c.want(`{"id":2,"error":"bad token","code":"bad-token"}`)
	c.send(`{"id":3,"do":"hello","token":"` + signed(Token{User: "leo", Expires: time.Now().Add(-time.Second)}) + `"}`)
	c.want(`{"id":3,"error":"token expired","code":"token-expired"}`)
	token := signed(Token{
		User:    "leo",
		Read:    []string{"/users", "/messages/r1"},
		Write:   []string{"/users/leo", "/messages/r1"},
		Expires: time.Now().Add(time.Hour),
	})
	c.send(`{"id":4,"do":"hello","token":"` + token + `","session":"a/b"}`)
	c.want(`{"id":4,"error":"bad name \"a/b\""}`)
	c.send(`{"id":4,"do":"hello","token":"` + token + `","session":"` + strings.Repeat("s", maxSession+1) + `"}`)
	c.want(`{"id":4,"error":"session is over 128 bytes"}`)
	c.send(`{"id":5,"do":"hello","token":"` + token + `","session":"s42"}`)
	c.want(`{"id":5,"ok":true,"rev":2,"user":"leo"}`)

	bob := signed(Token{User: "bob", Expires: time.Now().Add(time.Hour)})
	c.send(`{"id":5,"do":"hello","token":"` + bob + `"}`)
	c.want(`{"id":5,"error":"this connection belongs to another user"}`)

	c.send(`{"id":6,"do":"watch","path":"/users","where":[["city","==","Paris"],["online","==",true]]}`)
	c.want(`{"id":6,"rev":2,"result":{}}`)
	c.send(`{"id":7,"do":"set","path":"/users/leo","value":{"city":"Paris","age":25}}`)
	c.want(`{"id":7,"ok":true,"rev":3,"card":true}`)
	c.send(`{"id":8,"do":"get","path":"/users/leo/age"}`)
	c.want(`{"id":8,"rev":3,"value":25}`)
	c.send(`{"id":6,"do":"unwatch"}`)
	c.want(`{"id":6,"ok":true}`)
	c.send(`{"id":9,"do":"set","path":"/users/leo/online","value":true,"whileConnected":true}`)
	c.want(`{"id":9,"ok":true,"rev":4}`)

	for _, tt := range [][2]string{
		{`"do":"get","path":"/messages/r10"`, `not allowed to read /messages/r10","code":"not-allowed`},
		{`"do":"get","path":"/users/"`, `bad name \"\"`},
		{`"do":"watch","path":"/users","where":[["name","==",1]]`, "no index on /users for name"},
		{`"do":"set","path":"/users/leo2","value":{}`, `not allowed to write /users/leo2","code":"not-allowed`},
		{`"do":"delete","path":"/users"`, `not allowed to write /users","code":"not-allowed`},
		{`"do":"set","path":"/users/leo"`, "no value"},
		{`"do":"set","path":"/users/leo","value":5`, "a card must be an object"},
		{`"do":"set","path":"/users/leo","value":{"a/b":5}`, `bad name \"a/b\"`},
		{`"do":"set","path":"/messages/r1","value":{}`, "/messages/r1 is a folder, not a card"},
		{`"do":"update","path":"/users/leo","value":{},"whileConnected":true`, "whileConnected only works when setting a field"},
		{`"do":"get","path":"/users","limit":"x"`, "bad message"},
		{`"do":"dance","path":"/users"`, "unknown request dance"},
	} {
		c.send(`{"id":10,` + tt[0] + `}`)
		c.want(`{"id":10,"error":"` + tt[1] + `"}`)
	}
	c.send(`{"id":11,"do":"delete","path":"/messages/r1"}`)
	c.want(`{"id":11,"ok":true,"rev":5}`)
}

func TestTokenExpires(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	c := dial(t, db)
	hello := func(id string, d time.Duration, read ...string) {
		c.send(`{"id":` + id + `,"do":"hello","session":"s","token":"` + signed(Token{User: "leo", Read: read, Expires: time.Now().Add(d)}) + `"}`)
		c.want(`{"id":` + id + `,"ok":true,"rev":2,"user":"leo"}`)
	}
	hello("1", 300*time.Millisecond, "/")
	c.send(`{"id":2,"do":"watch","path":"/users"}`)
	c.want(`{"id":2,"rev":2,"result":{}}`)
	c.want(`{"id":2,"error":"token expired","code":"token-expired"}`)
	c.send(`{"id":3,"do":"get","path":"/users"}`)
	c.want(`{"id":3,"error":"token expired","code":"token-expired"}`)

	hello("4", 200*time.Millisecond, "/")
	c.send(`{"id":40,"do":"watch","path":"/users"}`)
	c.want(`{"id":40,"rev":2,"result":{}}`)
	hello("41", time.Hour, "/") // in time, so the watch goes on
	time.Sleep(300 * time.Millisecond)
	c.send(`{"id":40,"do":"unwatch"}`)
	c.want(`{"id":40,"ok":true}`)
	c.send(`{"id":5,"do":"watch","path":"/users"}`)
	c.want(`{"id":5,"rev":2,"result":{}}`)
	c.send(`{"id":6,"do":"watch","path":"/private/leo"}`)
	c.want(`{"id":6,"rev":2,"value":null}`)
	c.send(`{"id":7,"do":"hello","token":"` + signed(Token{User: "leo", Read: []string{"/users"}, Expires: time.Now().Add(time.Hour)}) + `"}`)
	c.want(`{"id":6,"error":"not allowed to read /private/leo","code":"not-allowed"}`)
	c.want(`{"id":7,"ok":true,"rev":2,"user":"leo"}`)
	db.must(t, "set", "/users/leo/city", "Paris")
	c.want(`{"id":5,"rev":3,"cards":{"leo":{"city":"Paris"}}}`)
}

func (db *DB) fill(t *testing.T, cards int) {
	for i := range cards {
		db.must(t, "set", fmt.Sprintf("/private/%d", i), map[string]any{"x": strings.Repeat("x", 1000000)})
	}
}

func (c testConn) hello() {
	c.send(`{"id":1,"do":"hello","token":"` + signed(Token{User: "leo", Read: []string{"/"}, Expires: time.Now().Add(time.Hour)}) + `"}`)
	_, _, err := c.ws.Read(context.Background())
	if err != nil {
		c.Fatal(err)
	}
}

func TestUnreadReplies(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	db.fill(t, 1)
	bad := `{"id":2,"path":"/users","do":"` + strings.Repeat("x", 1000000) + `"}`
	for _, ask := range []string{`{"id":2,"do":"get","path":"/private"}`, `{"id":2,"do":"watch","path":"/private"}`, bad} {
		c := dial(t, db)
		c.hello()
		go func() {
			for range 300 {
				if c.ws.Write(context.Background(), websocket.MessageText, []byte(ask)) != nil {
					return
				}
			}
		}()
	}
	time.Sleep(3 * time.Second)
	runtime.GC()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	if mem.HeapAlloc > 300<<20 {
		t.Errorf("%d MB in use for clients that don't read", mem.HeapAlloc>>20)
	}
}

// TestOneClientCantFillTheLine holds up the writer while one client sends far more than it should.
func TestOneClientCantFillTheLine(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	small, big := dial(t, db), dial(t, db)
	for _, c := range []testConn{small, big} {
		c.send(`{"id":1,"do":"hello","token":"` + signed(Token{User: "leo", Write: []string{"/"}, Expires: time.Now().Add(time.Hour)}) + `"}`)
		c.want(`{"id":1,"ok":true,"rev":2,"user":"leo"}`)
	}
	busy := make(chan struct{})
	db.requests <- request{do: func() error { <-busy; return nil }}
	for i := range 3 * maxSaves {
		small.send(fmt.Sprintf(`{"id":%d,"do":"set","path":"/private/small/n","value":%d}`, i, i))
	}
	for i := range 8 {
		big.send(fmt.Sprintf(`{"id":%d,"do":"set","path":"/private/big/%d","value":"%s"}`, i, i, strings.Repeat("x", 1000000)))
	}
	time.Sleep(300 * time.Millisecond)
	if n := len(db.requests); n < maxSaves || n > maxSaves+6 {
		t.Errorf("%d saves in line", n)
	}
	close(busy)
	for i := range 3 * maxSaves {
		_, got, err := small.ws.Read(context.Background())
		if err != nil || !strings.HasPrefix(string(got), fmt.Sprintf(`{"id":%d,"ok":true,`, i)) {
			t.Fatalf("save %d: got %s, %v", i, got, err)
		}
	}
}

// TestSlowLine reads a big result so slowly that pings are due while it is on its way,
// also after the server has passed all of it on and sent something small.
func TestSlowLine(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	db.fill(t, 7)
	c := dial(t, db)
	c.ws.SetReadLimit(-1)
	c.hello()
	c.send(`{"id":2,"do":"get","path":"/private"}`)
	go func() {
		for c.ws.Write(context.Background(), websocket.MessageText, []byte(`{"id":3,"do":"unwatch"}`)) == nil {
			time.Sleep(time.Second)
		}
	}()
	_, r, err := c.ws.Reader(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for size := 0; ; {
		n, err := io.CopyN(io.Discard, r, 50<<10)
		size += int(n)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("after %d bytes: %v", size, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestPatience(t *testing.T) {
	c := &conn{opened: time.Now()}
	if c.waiting() {
		t.Fatal("waiting before anything was sent")
	}

	const chunk = 100_000
	before := time.Since(c.opened).Nanoseconds()
	c.extendPatience(chunk)
	if !c.waiting() {
		t.Fatal("expected waiting after extendPatience")
	}
	if got, minWant := c.patience.Load(), before+chunk*int64(timePerByte); got < minWant {
		t.Fatalf("patience = %d, want >= %d", got, minWant)
	}

	// Expired patience resets from now, not from the stale timestamp.
	expired := time.Since(c.opened).Nanoseconds() - 1
	c.patience.Store(expired)
	if c.waiting() {
		t.Fatal("still waiting after patience expired")
	}
	before = time.Since(c.opened).Nanoseconds()
	c.extendPatience(chunk)
	if got, minWant := c.patience.Load(), before+chunk*int64(timePerByte); got < minWant {
		t.Fatalf("patience after expiry = %d, want >= %d", got, minWant)
	}

	// Concurrent extensions must not lose updates.
	const (
		goroutines = 16
		perG       = 100
		small      = 10_000
	)
	seed := time.Since(c.opened).Nanoseconds() + int64(time.Minute)
	c.patience.Store(seed)
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			for range perG {
				c.extendPatience(small)
			}
		})
	}
	wg.Wait()
	want := seed + goroutines*perG*small*int64(timePerByte)
	if got := c.patience.Load(); got != want {
		t.Fatalf("concurrent patience = %d, want %d", got, want)
	}
}

// TestSessionAfterSaves says hello again, now with a session, while earlier saves are still in line.
func TestSessionAfterSaves(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	c := dial(t, db)
	hello := `{"id":1,"do":"hello","token":"` + signed(Token{User: "leo", Write: []string{"/"}, Expires: time.Now().Add(time.Hour)}) + `"`
	c.send(hello + "}")
	c.want(`{"id":1,"ok":true,"rev":2,"user":"leo"}`)
	busy := make(chan struct{})
	db.requests <- request{do: func() error { <-busy; return nil }}
	c.send(`{"id":2,"do":"delete","path":"/users/leo"}`)
	c.send(`{"id":3,"do":"set","path":"/users/leo/city","value":"Rome"}`)
	c.send(hello + `,"session":"s"}`)
	time.Sleep(100 * time.Millisecond)
	close(busy)
	c.want(`{"id":2,"ok":true,"rev":3}`)
	c.want(`{"id":3,"ok":true,"rev":3}`)
	c.want(`{"id":1,"ok":true,"rev":3,"user":"leo"}`)
}

func TestTooManyWatches(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	c := dial(t, db)
	c.hello()
	for i := range maxWatches {
		c.send(fmt.Sprintf(`{"id":%d,"do":"watch","path":"/users","where":[["age",">",%d]]}`, i+2, i))
		c.want(fmt.Sprintf(`{"id":%d,"rev":2,"result":{}}`, i+2))
	}
	c.send(`{"id":5000,"do":"watch","path":"/users"}`)
	c.want(`{"id":5000,"error":"a client can't have more than 1000 watches","code":"too-many"}`)
	c.send(`{"id":2,"do":"watch","path":"/users"}`)
	c.want(`{"id":2,"rev":2,"result":{}}`)
	c.send(`{"id":3,"do":"unwatch"}`)
	c.want(`{"id":3,"ok":true}`)
	c.send(`{"id":5000,"do":"watch","path":"/users"}`)
	c.want(`{"id":5000,"rev":2,"result":{}}`)
}

func TestErrorCodes(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	db.fill(t, 17)
	c := dial(t, db)
	c.hello()
	c.send(`{"id":2,"do":"get","path":"/private"}`)
	c.want(`{"id":2,"error":"result is over 16777216 bytes, use a limit","code":"result-too-big"}`)
	c.send(`{"id":2,"do":"watch","path":"/private"}`)
	c.want(`{"id":2,"error":"result is over 16777216 bytes, use a limit","code":"result-too-big"}`)
	p, _ := db.place("/users")
	p.indexes[2].ready.Store(false)
	c.send(`{"id":3,"do":"get","path":"/users","sort":"age"}`)
	c.want(`{"id":3,"error":"the index on /users for age is still being built","code":"index-not-ready"}`)
}

func TestCompression(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	db.fill(t, 3)
	var received atomic.Int64
	s := httptest.NewServer(&server{db, []byte(testSecret)})
	defer s.Close()
	ws, r, err := websocket.Dial(context.Background(), s.URL, &websocket.DialOptions{
		CompressionMode: websocket.CompressionNoContextTakeover,
		HTTPClient: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := net.Dial(network, addr)
			return countingConn{c, &received}, err
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if got := r.Header.Get("Sec-WebSocket-Extensions"); !strings.HasPrefix(got, "permessage-deflate") {
		t.Fatalf("extensions are %q", got)
	}
	ws.SetReadLimit(-1)
	c := testConn{t, ws}
	c.hello()
	c.send(`{"id":2,"do":"get","path":"/private"}`)
	_, got, err := ws.Read(context.Background())
	if err != nil || len(got) < 3_000_000 {
		t.Fatalf("got %d bytes, %v", len(got), err)
	}
	if n := received.Load(); n > 100_000 {
		t.Errorf("%d bytes on the line", n)
	}

	// Longer ones aren't compressed.
	db.fill(t, 5)
	received.Store(0)
	c.send(`{"id":2,"do":"get","path":"/private"}`)
	if _, _, err := ws.Read(context.Background()); err != nil || received.Load() < 5_000_000 {
		t.Errorf("%d bytes on the line, %v", received.Load(), err)
	}

	// The limit for a message counts what it unpacks to.
	c.send(`{"id":3,"do":"` + strings.Repeat("x", 3<<20) + `"}`)
	if _, got, err := ws.Read(context.Background()); err == nil {
		t.Errorf("got %s", got)
	}
}

type countingConn struct {
	net.Conn
	received *atomic.Int64
}

func (c countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.received.Add(int64(n))
	return n, err
}

func TestBigMessageBeforeHello(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	c := dial(t, db)
	c.send(`{"id":1,"do":"` + strings.Repeat("x", maxHello) + `"}`)
	if _, got, err := c.ws.Read(context.Background()); err == nil {
		t.Errorf("got %s", got)
	}
}

func TestExpiredConnectionCloses(t *testing.T) {
	db := openTest(t, t.TempDir(), testSchema)
	c := dial(t, db)
	c.send(`{"id":1,"do":"hello","token":"` + signed(Token{User: "leo", Expires: time.Now().Add(200 * time.Millisecond)}) + `"}`)
	c.want(`{"id":1,"ok":true,"rev":2,"user":"leo"}`)
	start := time.Now()
	c.closed()
	if took := time.Since(start); took < helloTime {
		t.Errorf("closed after %v", took)
	}
}

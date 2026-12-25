package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	maxHello    = 64 << 10
	timePerByte = 20 * time.Microsecond // 50 KB a second, the slowest line that works
	maxSession  = 128
	maxHolds    = 1000 // for one session
	minCompress = 16 << 10
	maxCompress = 4 << 20 // some versions of Node hang up on a message that unpacks to more
)

var (
	pingEvery = 20 * time.Second
	helloTime = 10 * time.Second // to send a token, also after one has expired
)

var errExpired = coded{code: "token-expired", text: "token expired"}

type ask struct {
	ID             int64
	Do             string
	Token, Session string
	Path           string
	Value          json.RawMessage
	WhileConnected bool
	Restore        bool                       // set only what the session lost
	Saves          []json.RawMessage          // asks, read once there aren't too many
	Expect         map[string]json.RawMessage // by path
	Filter
}

type server struct {
	db     *DB
	secret []byte
}

// conn is one client. Only serve's own goroutine touches what is below out.
type conn struct {
	*server
	out     *outbox
	ws      *websocket.Conn
	token   Token
	expiry  *time.Timer
	joined  time.Time
	expired bool // and the watches have ended
	session string
	link    *link // nil without a session
	watches map[int64]*watch

	// opened anchors patience to Go's monotonic clock.
	opened time.Time
	// patience is nanoseconds since opened when a client on a slow line can be expected to have what was sent.
	patience atomic.Int64
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Any site may connect: access comes from the token in the first message, not from cookies.
	// An update goes to every watcher and would be compressed for each of them, so only long messages are.
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify:   true,
		CompressionMode:      websocket.CompressionNoContextTakeover,
		CompressionThreshold: minCompress,
	})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(maxHello) // a compressed message costs its sender next to nothing
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := &conn{server: s, out: newOutbox(), ws: ws, expiry: time.NewTimer(helloTime), opened: time.Now(), watches: map[int64]*watch{}}
	go c.send(ctx, ws)
	go c.ping(ctx, ws)
	// Reading a little ahead lets pongs through while a big result is on its way out.
	asks := make(chan []byte, 16)
	go func() {
		defer close(asks)
		for {
			_, raw, err := ws.Read(ctx)
			if err != nil {
				return
			}
			select {
			case asks <- raw:
			case <-ctx.Done():
				return
			}
		}
	}()
	c.serve(asks)
	c.db.logins.remove(c)
	if !c.joined.IsZero() {
		say(c.token.User, "leave", "after ", time.Since(c.joined).Round(time.Second))
	}
	c.out.close()
	for id := range c.watches {
		c.unwatch(id)
	}
	if c.link != nil {
		c.db.requests <- request{from: c.link, do: func() error { c.db.disconnect(c.link); return nil }}
	}
}

func (c *conn) serve(asks <-chan []byte) {
	for {
		select {
		case raw, ok := <-asks:
			if !ok {
				return
			}
			c.out.waitForRoom()
			var a ask
			err := json.Unmarshal(raw, &a)
			if err != nil {
				err = errors.New("bad message")
			} else {
				err = c.answer(a)
			}
			if err != nil {
				c.out.reply(failure(a.ID, err))
			}
			switch {
			case !verbose:
			case err != nil:
				say(c.token.User, "error", a.Do, " ", a.Path, ": ", err)
			default:
				say(c.token.User, a.Do, a.Path)
			}
		case <-c.expiry.C:
			if c.joined.IsZero() || c.expired {
				return
			}
			c.expired = true
			c.expiry.Reset(helloTime)
			for id, w := range c.watches {
				w.end(failure(id, errExpired))
				c.unwatch(id)
			}
		}
	}
}

func (c *conn) extendPatience(bytes int) {
	now := time.Since(c.opened).Nanoseconds()
	add := int64(bytes) * int64(timePerByte)
	for {
		old := c.patience.Load()
		if c.patience.CompareAndSwap(old, max(old, now)+add) {
			return
		}
	}
}

func (c *conn) waiting() bool {
	return time.Since(c.opened).Nanoseconds() < c.patience.Load()
}

func (c *conn) send(ctx context.Context, ws *websocket.Conn) {
	defer ws.CloseNow()
	defer c.out.close()
	for {
		all, ok := c.out.take()
		if !ok {
			return
		}
		for _, m := range all {
			text, err := json.Marshal(m)
			if err != nil {
				panic(err)
			}
			c.extendPatience(len(text))
			if write(ctx, ws, text) != nil {
				return
			}
		}
	}
}

func write(ctx context.Context, ws *websocket.Conn, text []byte) error {
	if len(text) < maxCompress {
		return ws.Write(ctx, websocket.MessageText, text)
	}
	w, err := ws.Writer(ctx, websocket.MessageText)
	if err != nil {
		return err
	}
	// The size of the first piece decides whether the message is compressed.
	if _, err := w.Write(text[:1]); err != nil {
		return err
	}
	if _, err := w.Write(text[1:]); err != nil {
		return err
	}
	return w.Close()
}

// ping drops a client that doesn't answer a ping within two intervals. It holds off while a big
// message is on its way: a ping can't overtake it, so the answer would come too late.
func (c *conn) ping(ctx context.Context, ws *websocket.Conn) {
	defer ws.CloseNow()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pingEvery):
		}
		if c.waiting() {
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, 2*pingEvery)
		err := ws.Ping(ctx)
		cancel()
		if err != nil {
			return
		}
	}
}

// answer replies to one request, now or once it is on disk. If it returns an error, that is the reply.
func (c *conn) answer(a ask) error {
	if a.Do == "hello" {
		return c.hello(a)
	}
	if c.joined.IsZero() {
		return errors.New("say hello first")
	}
	if c.db.logins.expired(c.token) {
		return errExpired
	}
	if a.Do == "unwatch" {
		c.unwatch(a.ID)
		c.out.reply(message{ID: a.ID, OK: true})
		return nil
	}
	if a.Do == "batch" {
		return c.batch(a)
	}
	if a.Expect != nil {
		return errors.New("expect only works in a batch")
	}
	p, err := c.db.place(a.Path)
	if err != nil {
		return err
	}
	switch a.Do {
	case "get", "watch":
		if !allowed(c.token.Read, a.Path) {
			return notAllowed("read", a.Path)
		}
		q, err := p.query(a.Filter)
		if err != nil {
			return err
		}
		if a.Do == "watch" {
			c.unwatch(a.ID)
			if len(c.watches) >= maxWatches {
				return coded{code: "too-many", text: fmt.Sprintf("a client can't have more than %d watches", maxWatches)}
			}
			w := &watch{query: q, id: a.ID, out: c.out}
			if err := c.db.watch(w); err != nil {
				return err
			}
			c.watches[a.ID] = w
			return nil
		}
		cards, rev, err := c.db.get(q)
		if err != nil {
			return err
		}
		c.out.reply(q.result(a.ID, rev, cards))
		return nil
	case "set", "update", "delete":
		if !allowed(c.token.Write, a.Path) {
			return notAllowed("write", a.Path)
		}
		return c.save(a, p)
	}
	return errors.New("unknown request " + a.Do)
}

// edit turns a set, update or delete into the fields it writes.
func (a ask) edit(p place) (edit, error) {
	if p.card == "" {
		return nil, errors.New(a.Path + " is a folder, not a card")
	}
	if a.Do == "delete" {
		return edit{p.field: ""}, nil
	}
	if a.Value == nil {
		return nil, errors.New("no value")
	}
	var v any
	if err := json.Unmarshal(a.Value, &v); err != nil {
		return nil, err
	}
	e, err := p.edit(v)
	if err != nil {
		return nil, err
	}
	if _, ok := e[p.field]; !ok && a.Do == "set" {
		e[p.field] = "" // clears what the new value doesn't cover
	}
	return e, nil
}

func (c *conn) save(a ask, p place) error {
	link := c.link // the writer runs this later, when a hello may have set another one
	r := request{from: link, done: func(rev uint64, err error) {
		c.out.countSave(-1, -len(a.Value))
		if err != nil {
			c.out.reply(failure(a.ID, err))
			return
		}
		c.out.reply(message{ID: a.ID, OK: true, Rev: rev, Card: a.Do == "set" && p.field == ""})
	}}
	if a.Do == "delete" {
		r.alone = p.card == ""
		r.do = func() error {
			c.db.disown(link, p)
			if p.card == "" {
				c.db.deleteFolder(p)
				return nil
			}
			return c.db.save(p, edit{p.field: ""})
		}
		c.out.countSave(1, len(a.Value))
		c.db.requests <- r
		return nil
	}
	e, err := a.edit(p)
	if err != nil {
		return err
	}
	if a.WhileConnected {
		if a.Do != "set" || p.field == "" {
			return errors.New("whileConnected only works when setting a field")
		}
		if link == nil {
			return errors.New("whileConnected needs a session")
		}
	}
	r.do = func() error {
		if a.Do == "set" && p.field == "" {
			return c.db.replace(p, e)
		}
		if a.WhileConnected && !c.db.canHold(link, p) {
			return coded{code: "too-many", text: fmt.Sprintf("a session can't hold more than %d fields", maxHolds)}
		}
		if a.Restore && a.WhileConnected {
			return c.db.restore(link, p, e)
		}
		if err := c.db.save(p, e); err != nil {
			return err
		}
		if a.WhileConnected {
			c.db.own(link, p)
		} else if a.Do == "set" {
			c.db.disown(link, p)
		}
		return nil
	}
	c.out.countSave(1, len(a.Value))
	c.db.requests <- r
	return nil
}

func (c *conn) hello(a ask) error {
	t, err := parseToken(c.secret, a.Token)
	if err != nil {
		return err
	}
	if !c.joined.IsZero() && t.User != c.token.User {
		return errors.New("this connection belongs to another user")
	}
	r := request{done: func(rev uint64, _ error) {
		c.out.reply(message{ID: a.ID, OK: true, Rev: rev, User: t.User, ExpiresIn: max(1, time.Until(t.Expires).Milliseconds())})
	}}
	joins := a.Session != "" && c.link == nil
	if joins {
		if len(a.Session) > maxSession {
			return fmt.Errorf("session is over %d bytes", maxSession)
		}
		if err := checkName(a.Session); err != nil {
			return err
		}
	} else if a.Session != "" && a.Session != c.session {
		return errors.New("this connection already has a session")
	}
	if !c.db.logins.add(c, t) {
		return errExpired
	}
	if joins {
		c.link, c.session = newLink(t.User, a.Session), a.Session
		r.do = func() error { c.db.connect(c.link); return nil }
	}
	c.expired = false
	if c.joined.IsZero() {
		c.ws.SetReadLimit(2 * maxCard)
		c.joined = time.Now()
		say(t.User, "join")
	}
	for id, w := range c.watches {
		if !allowed(t.Read, w.path()) {
			w.end(failure(id, notAllowed("read", w.path())))
			c.unwatch(id)
		}
	}
	c.db.requests <- r
	return nil
}

func (c *conn) unwatch(id int64) {
	if w := c.watches[id]; w != nil {
		delete(c.watches, id)
		c.db.unwatch(w)
	}
}

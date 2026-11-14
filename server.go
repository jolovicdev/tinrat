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
	helloTime   = 10 * time.Second
	timePerByte = 20 * time.Microsecond // 50 KB a second, the slowest line that works
)

var pingEvery = 20 * time.Second

var errExpired = errors.New("token expired")

type ask struct {
	ID    int64
	Do    string
	Token string
	Path  string
	Value json.RawMessage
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
	token   Token
	expiry  *time.Timer
	joined  time.Time
	watches map[int64]*watch

	// patience is when a client on a slow line can be expected to have what was sent, in Unix nanoseconds.
	patience atomic.Int64
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Any site may connect: access comes from the token in the first message, not from cookies.
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(2 * maxCard)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := &conn{server: s, out: newOutbox(), expiry: time.NewTimer(helloTime), watches: map[int64]*watch{}}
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
	if !c.joined.IsZero() {
		say(c.token.User, "leave", "after ", time.Since(c.joined).Round(time.Second))
	}
	c.out.close()
	for id := range c.watches {
		c.unwatch(id)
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
				c.out.reply(message{ID: a.ID, Error: err.Error()})
			}
			switch {
			case !verbose:
			case err != nil:
				say(c.token.User, "error", a.Do, " ", a.Path, ": ", err)
			default:
				say(c.token.User, a.Do, a.Path)
			}
		case <-c.expiry.C:
			if c.joined.IsZero() {
				return
			}
			for id, w := range c.watches {
				w.end(message{ID: id, Error: errExpired.Error()})
				c.unwatch(id)
			}
		}
	}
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
			from := max(c.patience.Load(), time.Now().UnixNano())
			c.patience.Store(from + int64(len(text))*int64(timePerByte))
			if ws.Write(ctx, websocket.MessageText, text) != nil {
				return
			}
		}
	}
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
		if time.Now().UnixNano() < c.patience.Load() {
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
	if !time.Now().Before(c.token.Expires) {
		return errExpired
	}
	if a.Do == "unwatch" {
		c.unwatch(a.ID)
		c.out.reply(message{ID: a.ID, OK: true})
		return nil
	}
	p, err := c.db.place(a.Path)
	if err != nil {
		return err
	}
	switch a.Do {
	case "get", "watch":
		if !allowed(c.token.Read, a.Path) {
			return errors.New("not allowed to read " + a.Path)
		}
		q, err := p.query(a.Filter)
		if err != nil {
			return err
		}
		if a.Do == "watch" {
			c.unwatch(a.ID)
			if len(c.watches) >= maxWatches {
				return fmt.Errorf("a client can't have more than %d watches", maxWatches)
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
			return errors.New("not allowed to write " + a.Path)
		}
		return c.save(a, p)
	}
	return errors.New("unknown request " + a.Do)
}

func (c *conn) save(a ask, p place) error {
	r := request{done: func(rev uint64, err error) {
		c.out.countSave(-1, -len(a.Value))
		if err != nil {
			c.out.reply(message{ID: a.ID, Error: err.Error()})
			return
		}
		c.out.reply(message{ID: a.ID, OK: true, Rev: rev})
	}}
	if a.Do == "delete" {
		r.alone = p.card == ""
		r.do = func() error {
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
	if p.card == "" {
		return errors.New(a.Path + " is a folder, not a card")
	}
	if a.Value == nil {
		return errors.New("no value")
	}
	var v any
	if err := json.Unmarshal(a.Value, &v); err != nil {
		return err
	}
	e, err := p.edit(v)
	if err != nil {
		return err
	}
	if _, ok := e[p.field]; !ok && a.Do == "set" {
		e[p.field] = "" // clears what the new value doesn't cover
	}
	r.do = func() error { return c.db.save(p, e) }
	c.out.countSave(1, len(a.Value))
	c.db.requests <- r
	return nil
}

func (c *conn) hello(a ask) error {
	t, err := parseToken(c.secret, a.Token)
	if err != nil {
		return err
	}
	if !time.Now().Before(t.Expires) {
		return errExpired
	}
	if !c.joined.IsZero() && t.User != c.token.User {
		return errors.New("this connection belongs to another user")
	}
	r := request{done: func(rev uint64, _ error) {
		c.out.reply(message{ID: a.ID, OK: true, Rev: rev, ExpiresIn: max(1, time.Until(t.Expires).Milliseconds())})
	}}
	c.token = t
	if c.joined.IsZero() {
		c.joined = time.Now()
		say(t.User, "join")
	}
	c.expiry.Reset(time.Until(t.Expires))
	for id, w := range c.watches {
		if !allowed(t.Read, w.path()) {
			w.end(message{ID: id, Error: "not allowed to read " + w.path()})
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

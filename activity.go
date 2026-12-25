package main

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	keepSamples = 300 // one a second
	keepRecent  = 40
	showQueries = 40
	showUsers   = 100
)

// activity is what connections and watches leave behind for the dashboard.
type activity struct {
	saves, reads meter
	sent         atomic.Int64 // updates handed to watches

	mu      sync.Mutex
	clients map[*conn]client
	recent  []operation // newest last
	samples []sample    // oldest first
}

type client struct {
	user  string
	since time.Time
}

type operation struct {
	At   time.Time `json:"at"`
	User string    `json:"user"`
	Do   string    `json:"do"`
	Path string    `json:"path"`
}

func (a *activity) join(c *conn, user string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.clients[c] = client{user, time.Now()}
}

func (a *activity) leave(c *conn) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.clients, c)
}

func (a *activity) note(user, do, path string) {
	if do == "unwatch" {
		return // clients also send it to see whether the connection is alive
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.recent) == keepRecent {
		a.recent = slices.Delete(a.recent, 0, 1)
	}
	a.recent = append(a.recent, operation{time.Now(), user, do, path})
}

// meter counts how long things took, in steps of a quarter of a power of two.
type meter struct {
	mu    sync.Mutex
	steps [100]int
}

func (m *meter) add(d time.Duration) {
	step := int(4 * math.Log2(max(1, float64(d)/float64(time.Microsecond))))
	m.mu.Lock()
	m.steps[min(step, len(m.steps)-1)]++
	m.mu.Unlock()
}

// timing is in milliseconds. Slow is what 99 out of 100 stay under.
type timing struct {
	Count   int     `json:"count"`
	Typical float64 `json:"typical"`
	Slow    float64 `json:"slow"`
}

// take returns what came in since the last take.
func (m *meter) take() timing {
	m.mu.Lock()
	steps := m.steps
	clear(m.steps[:])
	m.mu.Unlock()
	var t timing
	for _, n := range steps {
		t.Count += n
	}
	at := func(share float64) float64 {
		left := int(math.Ceil(share * float64(t.Count)))
		for step, n := range steps {
			if left -= n; left <= 0 && t.Count > 0 {
				return math.Exp2((float64(step)+0.5)/4) / 1000
			}
		}
		return 0
	}
	t.Typical, t.Slow = at(0.5), at(0.99)
	return t
}

// sample is what happened in one second.
type sample struct {
	At      int64  `json:"at"` // Unix milliseconds
	Saves   timing `json:"saves"`
	Reads   timing `json:"reads"`
	Sent    int64  `json:"sent"`
	Waiting int    `json:"waiting"` // the most requests in line for the writer
	Clients int    `json:"clients"`
	Watches int    `json:"watches"`
	Queries int    `json:"queries"`
	Cached  int    `json:"cached"`
	Disk    uint64 `json:"disk"`
}

func (db *DB) watchActivity() {
	for now := range time.Tick(time.Second) {
		db.sample(now)
	}
}

func (db *DB) sample(now time.Time) {
	a := &db.activity
	s := sample{At: now.UnixMilli()}
	db.ask(context.Background(), func(uint64) {
		s.Queries, s.Watches = db.countWatches()
		s.Cached = db.cached
		s.Waiting, db.longest = db.longest, 0
	})
	s.Saves, s.Reads, s.Sent = a.saves.take(), a.reads.take(), a.sent.Swap(0)
	s.Disk = db.pebble.Metrics().DiskSpaceUsage()
	a.mu.Lock()
	defer a.mu.Unlock()
	s.Clients = len(a.clients)
	if len(a.samples) == keepSamples {
		a.samples = slices.Delete(a.samples, 0, 1)
	}
	a.samples = append(a.samples, s)
}

func (a *activity) samplesAfter(at int64) []sample {
	a.mu.Lock()
	defer a.mu.Unlock()
	i, _ := slices.BinarySearchFunc(a.samples, at+1, func(s sample, at int64) int { return int(s.At - at) })
	return slices.Clone(a.samples[i:])
}

type liveView struct {
	Path    string   `json:"path"`
	Where   [][3]any `json:"where,omitempty"`
	Sort    string   `json:"sort,omitempty"`
	Desc    bool     `json:"desc,omitempty"`
	Limit   int      `json:"limit,omitempty"`
	Watches int      `json:"watches"`
	Updates int64    `json:"updates"` // since the first client asked for it
}

type userView struct {
	User    string    `json:"user"`
	Clients int       `json:"clients"`
	Watches int       `json:"watches"`
	Since   time.Time `json:"since"`
}

type activityView struct {
	Queries     []liveView  `json:"queries"` // most watched first
	QueryCount  int         `json:"queryCount"`
	WatchCount  int         `json:"watchCount"`
	Users       []userView  `json:"users"` // newest first
	UserCount   int         `json:"userCount"`
	ClientCount int         `json:"clientCount"`
	Recent      []operation `json:"recent"`
	Latest      sample      `json:"latest"`
}

func (db *DB) activityView(ctx context.Context) (activityView, error) {
	var queries []liveView
	err := db.ask(ctx, func(uint64) {
		for _, group := range db.lives {
			for _, l := range group {
				queries = append(queries, l.view())
			}
		}
	})
	if err != nil {
		return activityView{}, err
	}
	v := activityView{QueryCount: len(queries)}
	for _, q := range queries {
		v.WatchCount += q.Watches
	}
	slices.SortFunc(queries, func(a, b liveView) int {
		if a.Watches != b.Watches {
			return b.Watches - a.Watches
		}
		return strings.Compare(a.Path, b.Path)
	})
	v.Queries = queries[:min(len(queries), showQueries)]

	a := &db.activity
	a.mu.Lock()
	defer a.mu.Unlock()
	users := map[string]*userView{}
	for c, info := range a.clients {
		u := users[info.user]
		if u == nil {
			u = &userView{User: info.user, Since: info.since}
			users[info.user] = u
		}
		u.Clients++
		u.Watches += int(c.watching.Load())
		if info.since.Before(u.Since) {
			u.Since = info.since
		}
	}
	for _, u := range users {
		v.Users = append(v.Users, *u)
	}
	slices.SortFunc(v.Users, func(a, b userView) int { return b.Since.Compare(a.Since) })
	v.UserCount, v.ClientCount = len(v.Users), len(a.clients)
	v.Users = v.Users[:min(len(v.Users), showUsers)]
	v.Recent = slices.Clone(a.recent)
	if len(a.samples) > 0 {
		v.Latest = a.samples[len(a.samples)-1]
	}
	return v, nil
}

// view describes the query. Clients with another order or a limit over maxTop may share an unlimited one.
func (l *live) view() liveView {
	return liveView{
		Path: l.path(), Where: l.filter.Where, Sort: l.filter.Sort, Desc: l.desc && l.limit > 0, Limit: l.limit,
		Watches: l.watches, Updates: l.updates.Load(),
	}
}

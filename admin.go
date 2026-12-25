package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"
)

var adminTime = 5 * time.Second

// admin answers /health and /metrics. Both ask the writer, so they fail when saves are stuck.
func (db *DB) admin(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), adminTime)
	defer cancel()
	metrics, err := db.metrics(ctx)
	switch {
	case err != nil:
		http.Error(w, "the writer doesn't answer", http.StatusServiceUnavailable)
	case r.URL.Path == "/health":
		io.WriteString(w, "ok\n")
	case r.URL.Path == "/metrics":
		io.WriteString(w, metrics)
	default:
		http.NotFound(w, r)
	}
}

func (db *DB) metrics(ctx context.Context) (string, error) {
	var text string
	err := db.ask(ctx, func(rev uint64) {
		queries, watches := db.countWatches()
		text = fmt.Sprintf(`# TYPE tinrat_revision counter
tinrat_revision %d
# TYPE tinrat_sessions gauge
tinrat_sessions %d
# TYPE tinrat_live_queries gauge
tinrat_live_queries %d
# TYPE tinrat_watches gauge
tinrat_watches %d
# TYPE tinrat_cached_bytes gauge
tinrat_cached_bytes %d
# TYPE tinrat_requests_waiting gauge
tinrat_requests_waiting %d
`, rev, len(db.sessions), queries, watches, db.cached, len(db.requests))
	})
	if err != nil {
		return "", err
	}
	return text, nil
}

// ask runs f on the writer's goroutine and waits for it. After an error, f may still run later.
func (db *DB) ask(ctx context.Context, f func(rev uint64)) error {
	asked := make(chan struct{})
	select {
	case db.requests <- request{done: func(rev uint64, _ error) { f(rev); close(asked) }}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-asked:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (db *DB) countWatches() (queries, watches int) {
	for _, group := range db.lives {
		for _, l := range group {
			queries++
			watches += l.watches
		}
	}
	return queries, watches
}

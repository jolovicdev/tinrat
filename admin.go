package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"
)

var adminTime = 5 * time.Second

// admin answers /health, /metrics and /revoke. The first two ask the writer, so they fail when saves are stuck.
func (db *DB) admin(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/revoke" {
		db.answerRevoke(w, r)
		return
	}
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
	answer := make(chan string, 1)
	ask := request{done: func(rev uint64, _ error) {
		queries, watches := 0, 0
		for _, group := range db.lives {
			for _, l := range group {
				queries++
				watches += l.watches
			}
		}
		answer <- fmt.Sprintf(`# TYPE tinrat_revision counter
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
	}}
	select {
	case db.requests <- ask:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	select {
	case text := <-answer:
		return text, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAdmin(t *testing.T) {
	old := adminTime
	adminTime = 50 * time.Millisecond
	defer func() { adminTime = old }()
	db := openTest(t, t.TempDir(), testSchema)
	defer db.shut(t)
	get := func(path string) (int, string) {
		w := httptest.NewRecorder()
		db.admin(w, httptest.NewRequest("GET", path, nil))
		return w.Code, w.Body.String()
	}
	out := newOutbox()
	db.mustWatch(t, out, 1, "/users", Filter{})
	db.mustWatch(t, out, 2, "/users", Filter{})
	db.joined(t, "s")
	if code, body := get("/health"); code != 200 || body != "ok\n" {
		t.Errorf("health says %d %q", code, body)
	}
	_, body := get("/metrics")
	for _, line := range []string{"tinrat_revision 2\n", "tinrat_sessions 1\n", "tinrat_live_queries 1\n", "tinrat_watches 2\n"} {
		if !strings.Contains(body, line) {
			t.Errorf("metrics lack %q:\n%s", line, body)
		}
	}
	if code, _ := get("/else"); code != 404 {
		t.Errorf("an unknown path gives %d", code)
	}

	stuck := make(chan struct{})
	db.requests <- request{do: func() error { <-stuck; return nil }}
	if code, _ := get("/health"); code != 503 {
		t.Errorf("health says %d while the writer is stuck", code)
	}
	close(stuck)
}

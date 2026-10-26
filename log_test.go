package main

import (
	"testing"
	"time"
)

func TestLine(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 6e6, time.UTC)
	for _, tt := range []struct {
		inColor         bool
		who, what, rest string
		want            string
	}{
		{false, "leo", "set", "/users/leo", "2026-01-02 03:04:05.006 leo        set     /users/leo"},
		{false, "a\nb", "get", "\x1b[2J", "2026-01-02 03:04:05.006 a?b        get     ?[2J"},
		{true, "leo", "error", "no", "\x1b[2m03:04:05.006\x1b[0m \x1b[94m● leo       \x1b[0m \x1b[1;31merror  \x1b[0m no"},
	} {
		if got := line(now, tt.inColor, tt.who, tt.what, tt.rest); got != tt.want {
			t.Errorf("\n got %q\nwant %q", got, tt.want)
		}
	}
}

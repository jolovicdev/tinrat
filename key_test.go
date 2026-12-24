package main

import (
	"cmp"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"strings"
	"testing"
)

func mustEncode(t testing.TB, v any) string {
	t.Helper()
	b, ok := encode(v)
	if !ok {
		t.Fatalf("no encoding for %v", v)
	}
	return b
}

func TestEncodedBytes(t *testing.T) {
	for _, tt := range []struct {
		v    any
		want string
	}{
		{false, "01"},
		{true, "02"},
		{-2.5, "033ffbffffffffffff"},
		{0.0, "038000000000000000"},
		{math.Copysign(0, -1), "038000000000000000"},
		{25.0, "03c039000000000000"},
		{100.0, "03c059000000000000"},
		{"Paris", "0450617269730001"},
		{"a\x00b", "046100ff620001"},
	} {
		if got := fmt.Sprintf("%x", mustEncode(t, tt.v)); got != tt.want {
			t.Errorf("%v: got %s, want %s", tt.v, got, tt.want)
		}
	}
	for _, v := range []any{nil, []any{1.0}, map[string]any{}} {
		if _, ok := encode(v); ok {
			t.Errorf("%v has an encoding", v)
		}
	}
}

func TestEncodingSortsLikeValues(t *testing.T) {
	numbers := []float64{0, 1, -1, math.MaxFloat64, -math.MaxFloat64, math.SmallestNonzeroFloat64, -math.SmallestNonzeroFloat64}
	for range 5000 {
		numbers = append(numbers, math.Trunc(rand.NormFloat64()*100), rand.NormFloat64()*math.Pow(10, float64(rand.Intn(40)-20)))
	}
	slices.Sort(numbers)
	checkOrder(t, numbers)

	texts := []string{"", "Paris", "Parish", "a", "a\x00", "a\x00\x01", "a\x01", "a\xff"}
	for range 5000 {
		b := make([]byte, rand.Intn(6))
		for i := range b {
			b[i] = "\x00\x01\x02ab\xfe\xff"[rand.Intn(7)]
		}
		texts = append(texts, string(b))
	}
	slices.Sort(texts)
	checkOrder(t, texts)

	order := []string{mustEncode(t, false), mustEncode(t, true), mustEncode(t, -math.MaxFloat64), mustEncode(t, math.MaxFloat64), mustEncode(t, "")}
	if !slices.IsSorted(order) {
		t.Error("types are out of order")
	}
}

// checkOrder puts different names behind equal prefixes too, the way index keys do.
func checkOrder[T cmp.Ordered](t *testing.T, sorted []T) {
	t.Helper()
	for i := range len(sorted) - 1 {
		a, b := mustEncode(t, sorted[i]), mustEncode(t, sorted[i+1])
		if cmp.Compare(sorted[i], sorted[i+1]) != strings.Compare(a, b) {
			t.Fatalf("%v and %v sort wrong", sorted[i], sorted[i+1])
		}
		if a != b && a+"zz" >= b+"aa" {
			t.Fatalf("%v and %v sort wrong with names behind them", sorted[i], sorted[i+1])
		}
		if encodedLen(a+"\x00\x01rest") != len(a) {
			t.Fatalf("wrong length for %v", sorted[i])
		}
	}
}

func TestAfter(t *testing.T) {
	for prefix, want := range map[string]string{"d/users/": "d/users0", "i\x03\xff\xff": "i\x04", "a\x01": "a\x02", "\x03\xbf\xb9\x99": "\x03\xbf\xb9\x9a"} {
		if got := after(prefix); got != want {
			t.Errorf("after(%q) = %q, want %q", prefix, got, want)
		}
	}
}

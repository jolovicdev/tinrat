package main

import (
	"cmp"
	"encoding/json"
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

func decodeOld(text string) any {
	var v any
	if text != "" {
		json.Unmarshal([]byte(text), &v)
	}
	return v
}

func TestEncodeJSONParity(t *testing.T) {
	cases := []string{
		// empty input and bools
		"",
		"true",
		"false",
		// zero and negative zero
		"0",
		"-0",
		"0.0",
		"-0.0",
		"0e0",
		"-0e5",
		"1e-500",
		"-1e-500",
		// ints and floats
		"1",
		"-1",
		"42",
		"-2.5",
		"25",
		"100",
		"1e5",
		"1E+5",
		"1e-5",
		"-3.14",
		"1.7976931348623157e308",
		"-1.7976931348623157e308",
		"5e-324",
		"-5e-324",
		// plain strings and unicode
		`""`,
		`"Paris"`,
		`"hello world"`,
		`"a<b&c>d"`,
		`"München"`,
		`"東京"`,
		`"😀"`,
		// invalid UTF-8 inside quotes
		"\"\xff\"",
		"\"a\x80b\"",
		// escapes and NUL
		`"\u0000"`,
		`"a\u0000b"`,
		`"a\u0000\u0001b"`,
		`"\""`,
		`"\\"`,
		`"a\nb\tc"`,
		`"\uD83D\uDE00"`,
		`"\u0061"`,
		// raw control chars (invalid JSON strings)
		"\"\x00\"",
		"\"a\nb\"",
		"\"a\tb\"",
		// maxPath boundaries (raw, escaped, and containing NUL)
		`"` + strings.Repeat("a", maxPath) + `"`,
		`"` + strings.Repeat("a", maxPath+1) + `"`,
		`"` + strings.Repeat(`\u0061`, maxPath) + `"`,
		`"` + strings.Repeat(`\u0061`, maxPath+1) + `"`,
		`"` + strings.Repeat("a", maxPath-1) + `\u0000"`,
		`"` + strings.Repeat("a", maxPath) + `\u0000"`,
		// non-indexable JSON values
		"null",
		"[]",
		"[1,2]",
		"{}",
		`{"a":1}`,
		// invalid JSON
		"1_000",
		"0x1",
		"0x1p2",
		"NaN",
		"Inf",
		"Infinity",
		"-Inf",
		"-Infinity",
		"+1",
		"1.",
		".1",
		"01",
		"-01",
		"1e",
		"1e+",
		"1e-",
		"-",
		"-.",
		`"`,
		`"unterminated`,
		`"a" "b"`,
		"truee",
		"falsee",
		"tru",
		"fals",
		"nul",
		`"\q"`,
	}
	for _, text := range cases {
		got, gotOK := encodeJSON(text)
		want, wantOK := encode(decodeOld(text))
		if got != want || gotOK != wantOK {
			t.Errorf("encodeJSON(%q) = (%x, %v), want (%x, %v)", text, got, gotOK, want, wantOK)
		}
	}
}

func TestEncodeJSONRejectsWhitespace(t *testing.T) {
	for _, text := range []string{" true", "true ", " 42", "42\n", " \"a\"", "\"a\" ", "\"a\"\n", "\"a\"\t", "\t1"} {
		if got, ok := encodeJSON(text); ok {
			t.Errorf("encodeJSON(%q) = (%x, true), want false", text, got)
		}
	}
}

func TestEncodeJSONRejectsOverflow(t *testing.T) {
	// json.Unmarshal returns ErrRange while writing float64(0), so the old decode
	// silently indexed overflowing numbers as 0; encodeJSON rejects them.
	for _, text := range []string{"1e999", "-1e999", "1e309", "-1e309"} {
		if got, ok := encodeJSON(text); ok {
			t.Errorf("encodeJSON(%q) = (%x, true), want false", text, got)
		}
	}
}

func TestEncodeRejectsNonFinite(t *testing.T) {
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if got, ok := encode(v); ok {
			t.Errorf("encode(%v) = (%x, true), want false", v, got)
		}
	}
}

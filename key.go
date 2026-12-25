package main

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Keys in Pebble:
//
//	d/users/leo/city        "Paris"
//	i/2/users/Paris/true/leo
//	o/users/leo/online/s42
//	m/revision               1042
//	m/indexes                [{"folder":"/users",...}]
//
// Values in an i key are encoded, so no slashes separate them.

// after returns the first key past every key that starts with prefix.
func after(prefix string) string {
	b := []byte(prefix)
	for b[len(b)-1] == 0xff {
		b = b[:len(b)-1]
	}
	b[len(b)-1]++
	return string(b)
}

// encode turns a JSON value into bytes that sort like the value.
// Lists, objects, null and long text have no encoding, so they are never in an index.
func encode(v any) (string, bool) {
	switch v := v.(type) {
	case bool:
		if v {
			return "\x02", true
		}
		return "\x01", true
	case float64:
		return encodeFloat(v)
	case string:
		return encodeString(v)
	}
	return "", false
}

// encodeJSON encodes a canonical JSON value directly without decoding into any.
// Leading or trailing whitespace is rejected.
func encodeJSON(text string) (string, bool) {
	if text == "" {
		return "", false
	}
	switch text[0] {
	case 't':
		if text == "true" {
			return "\x02", true
		}
	case 'f':
		if text == "false" {
			return "\x01", true
		}
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		if !isJSONNumber(text) {
			return "", false
		}
		f, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return "", false
		}
		return encodeFloat(f)
	case '"':
		if len(text) < 2 || text[len(text)-1] != '"' {
			return "", false
		}
		s := text[1 : len(text)-1]
		plain, nonASCII := true, false
		for i := range len(s) {
			c := s[i]
			if c == '"' || c == '\\' || c < 0x20 {
				plain = false
				break
			}
			if c >= 0x80 {
				nonASCII = true
			}
		}
		if plain && (!nonASCII || utf8.ValidString(s)) {
			return encodeString(s)
		}
		var out string
		if json.Unmarshal([]byte(text), &out) != nil {
			return "", false
		}
		return encodeString(out)
	}
	return "", false
}

func encodeFloat(v float64) (string, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "", false
	}
	if v == 0 {
		v = 0 // -0 and 0 are equal but have different bits
	}
	bits := math.Float64bits(v)
	if v < 0 {
		bits = ^bits
	} else {
		bits ^= 1 << 63
	}
	var b [9]byte
	b[0] = 3
	binary.BigEndian.PutUint64(b[1:], bits)
	return string(b[:]), true
}

func encodeString(v string) (string, bool) {
	if len(v) > maxPath {
		return "", false
	}
	return "\x04" + strings.ReplaceAll(v, "\x00", "\x00\xff") + "\x00\x01", true
}

func isJSONNumber(s string) bool {
	i := 0
	if i < len(s) && s[i] == '-' {
		i++
	}
	if i == len(s) {
		return false
	}
	if s[i] == '0' {
		i++
	} else if s[i] >= '1' && s[i] <= '9' {
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < len(s) && s[i] == '.' {
		i++
		if i == len(s) || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if i == len(s) || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	return i == len(s)
}

func encodedLen(s string) int {
	switch s[0] {
	case 1, 2:
		return 1
	case 3:
		return 9
	}
	return strings.Index(s, "\x00\x01") + 2
}

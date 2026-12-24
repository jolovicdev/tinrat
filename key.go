package main

import (
	"encoding/binary"
	"math"
	"strings"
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
		if v == 0 {
			v = 0 // -0 and 0 are equal but have different bits
		}
		bits := math.Float64bits(v)
		if v < 0 {
			bits = ^bits
		} else {
			bits ^= 1 << 63
		}
		return string(binary.BigEndian.AppendUint64([]byte{3}, bits)), true
	case string:
		if len(v) > maxPath {
			return "", false
		}
		return "\x04" + strings.ReplaceAll(v, "\x00", "\x00\xff") + "\x00\x01", true
	}
	return "", false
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

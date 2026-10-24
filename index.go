package main

import (
	"strconv"
	"sync/atomic"
)

const (
	buildStep  = 1000
	maxIndexed = 6*maxPath + 2 // no JSON for text of maxPath bytes is longer, so don't bother to read it
)

type index struct {
	number int
	fields []string
	ready  atomic.Bool // every card is in
}

func (x *index) prefix(dir string) string {
	return "i/" + strconv.Itoa(x.number) + dir + "/"
}

// key returns where a card sits in the index, and where its last value starts and stops.
// A card without all of the fields isn't in the index and gets "".
func (x *index) key(dir, name string, c card) (key string, start, stop int) {
	key = x.prefix(dir)
	for _, field := range x.fields {
		text := c[field]
		if len(text) > maxIndexed {
			return "", 0, 0
		}
		v, ok := encode(decode(text))
		if !ok {
			return "", 0, 0
		}
		start = len(key)
		key += v
	}
	return key + name, start, len(key)
}

// name returns the card at the end of an index key.
func (x *index) name(dir, key string) string {
	rest := key[len(x.prefix(dir)):]
	for range x.fields {
		rest = rest[encodedLen(rest):]
	}
	return rest
}

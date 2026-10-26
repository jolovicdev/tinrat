package main

import (
	"fmt"
	"hash/crc32"
	"os"
	"strings"
	"time"
	"unicode"
)

var (
	verbose bool
	inColor = isTerminal(os.Stderr) && os.Getenv("NO_COLOR") == ""
	palette = []int{32, 33, 34, 35, 36, 92, 93, 94, 95, 96} // everything but red, which is for errors
)

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// say logs one line. A name always gets the same color.
func say(who, what string, rest ...any) {
	fmt.Fprintln(os.Stderr, line(time.Now(), inColor, who, what, fmt.Sprint(rest...)))
}

func line(now time.Time, inColor bool, who, what, rest string) string {
	// Clients choose names and paths, so they could hold newlines or terminal codes.
	who, rest = printable(who), printable(rest)
	if !inColor {
		return fmt.Sprintf("%s %-10s %-7s %s", now.Format("2006-01-02 15:04:05.000"), who, what, rest)
	}
	color := palette[crc32.ChecksumIEEE([]byte(who))%uint32(len(palette))]
	mark := color
	if what == "error" {
		mark = 31
	}
	return fmt.Sprintf("\x1b[2m%s\x1b[0m \x1b[%dm● %-10s\x1b[0m \x1b[1;%dm%-7s\x1b[0m %s", now.Format("15:04:05.000"), color, who, mark, what, rest)
}

func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}

func die(err error) {
	say("tinrat", "error", err)
	os.Exit(1)
}

// pebbleLog passes on what goes wrong in Pebble, and the rest with -v.
type pebbleLog struct{}

func (pebbleLog) Infof(format string, args ...any) {
	if verbose {
		say("pebble", "info", fmt.Sprintf(format, args...))
	}
}

func (pebbleLog) Errorf(format string, args ...any) {
	say("pebble", "error", fmt.Sprintf(format, args...))
}

func (pebbleLog) Fatalf(format string, args ...any) {
	die(fmt.Errorf(format, args...))
}

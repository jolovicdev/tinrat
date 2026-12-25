package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	addr := flag.String("addr", ":7070", "address to listen on")
	dir := flag.String("dir", "data", "where the data lives")
	schemaFile := flag.String("schema", "schema.json", "folders and their indexes")
	backups := flag.String("backups", "", "copy the database into a new folder in here every hour")
	keep := flag.Int("keep", 24, "how many backups to keep")
	admin := flag.String("admin", "", "address for the dashboard, /health and /metrics, for example localhost:7071")
	flag.BoolVar(&verbose, "v", false, "log every request")
	flag.Parse()

	secret := os.Getenv("TINRAT_SECRET")
	if secret == "" {
		die(errors.New("TINRAT_SECRET is not set"))
	}
	if *keep < 1 {
		die(errors.New("-keep must be at least 1"))
	}
	if inBackup(*dir, *backups) {
		die(errors.New("-dir is in one of the -backups and would be deleted some day, so copy it somewhere else first"))
	}
	text, err := os.ReadFile(*schemaFile)
	if err != nil {
		die(err)
	}
	var schema Schema
	if err := json.Unmarshal(text, &schema); err != nil {
		die(fmt.Errorf("%s: %w", *schemaFile, err))
	}
	db, err := Open(*dir, schema)
	if err != nil {
		die(err)
	}
	backupNow := make(chan chan error)
	if *admin != "" {
		d := &dashboard{
			db: db, secret: []byte(secret), password: os.Getenv("TINRAT_ADMIN_PASSWORD"),
			dir: *dir, backups: *backups, keep: *keep, backupNow: backupNow,
		}
		go db.watchActivity()
		go func() {
			s := &http.Server{Addr: *admin, Handler: d.handler(), ReadTimeout: helloTime}
			die(s.ListenAndServe())
		}()
	}
	stop, forget := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(stop, forget) // a second signal stops at once, even during a backup
	say("tinrat", "listen", *addr)
	go func() {
		s := &http.Server{Addr: *addr, Handler: &server{db, []byte(secret)}, ReadTimeout: helloTime}
		die(s.ListenAndServe())
	}()

	var hour <-chan time.Time
	if *backups != "" {
		hour = time.Tick(time.Hour)
	}
	backup := func(now time.Time) error {
		err := db.backup(*backups, *keep, now)
		if err != nil {
			say("tinrat", "error", "backup: ", err)
		} else {
			say("tinrat", "backup", *backups)
		}
		return err
	}
	for {
		// Backups run here, so that stopping waits for one to finish.
		select {
		case now := <-hour:
			backup(now)
		case finished := <-backupNow:
			finished <- backup(time.Now())
		case <-stop.Done():
			finished := make(chan struct{})
			db.requests <- request{done: func(uint64, error) { close(finished) }}
			<-finished
			say("tinrat", "stop")
			return
		}
	}
}

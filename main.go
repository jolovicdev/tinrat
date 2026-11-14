package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
)

func main() {
	addr := flag.String("addr", ":7070", "address to listen on")
	dir := flag.String("dir", "data", "where the data lives")
	schemaFile := flag.String("schema", "schema.json", "folders and their indexes")
	flag.BoolVar(&verbose, "v", false, "log every request")
	flag.Parse()

	secret := os.Getenv("TINRAT_SECRET")
	if secret == "" {
		die(errors.New("TINRAT_SECRET is not set"))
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
	say("tinrat", "listen", *addr)
	s := &http.Server{Addr: *addr, Handler: &server{db, []byte(secret)}, ReadTimeout: helloTime}
	die(s.ListenAndServe())
}

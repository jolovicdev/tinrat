package main

import "errors"

// coded is an error that an app may want to react to. The code stays the same when the text gets better.
type coded struct {
	code, text string
	path       string // where a batch found something unexpected
}

func (e coded) Error() string { return e.text }

func notAllowed(what, path string) error {
	return coded{code: "not-allowed", text: "not allowed to " + what + " " + path}
}

func failure(id int64, err error) message {
	e, _ := errors.AsType[coded](err)
	return message{ID: id, Error: err.Error(), Code: e.code, Path: e.path}
}

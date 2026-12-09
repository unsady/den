// Package api serves den's JSON APIs: the app's and the one the agent's den
// command calls on the socket. A handler returns its error instead of
// writing it, and the error carries its HTTP status, so every handler
// answers a failure the same way: {"error": "..."} with that status.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// Func is a handler that returns its error, which ServeHTTP writes.
type Func func(w http.ResponseWriter, r *http.Request) error

func (f Func) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := f(w, r); err != nil {
		Fail(w, err)
	}
}

// Error is an error with the HTTP status that answers it.
type Error struct {
	Status int
	Err    error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// Status gives err the HTTP status that answers it; nil stays nil.
func Status(status int, err error) error {
	if err == nil {
		return nil
	}
	return &Error{Status: status, Err: err}
}

// Errorf is Status with an error formatted as fmt.Errorf does.
func Errorf(status int, format string, args ...any) error {
	return Status(status, fmt.Errorf(format, args...))
}

// Fail answers with err and its status, 500 for an error without one.
func Fail(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if e, ok := errors.AsType[*Error](err); ok {
		status = e.Status
	}
	JSON(w, status, map[string]string{"error": err.Error()})
}

// JSON answers with v and status. It returns nil, so a handler can end
// with it.
func JSON(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
	return nil
}

// Decode reads the request's JSON body into v, at most limit bytes, or any
// size when limit is 0. A body it cannot read is the client's error: 413
// over the limit, 400 otherwise; an empty one is io.EOF within it.
func Decode(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	var body io.Reader = r.Body
	if limit > 0 {
		body = http.MaxBytesReader(w, r.Body, limit)
	}
	if err := json.NewDecoder(body).Decode(v); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return Status(http.StatusRequestEntityTooLarge, err)
		}
		return Status(http.StatusBadRequest, err)
	}
	return nil
}

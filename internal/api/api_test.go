package api

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFunc(t *testing.T) {
	cases := []struct {
		name   string
		f      Func
		status int
		body   string
	}{
		{"reply", func(w http.ResponseWriter, r *http.Request) error {
			return JSON(w, http.StatusCreated, map[string]int{"n": 1})
		}, http.StatusCreated, `{"n":1}`},
		{"status", func(w http.ResponseWriter, r *http.Request) error {
			return Errorf(http.StatusNotFound, "no session %s", "s1")
		}, http.StatusNotFound, `{"error":"no session s1"}`},
		{"plain error", func(w http.ResponseWriter, r *http.Request) error {
			return errors.New("disk full")
		}, http.StatusInternalServerError, `{"error":"disk full"}`},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		c.f.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		if w.Code != c.status || strings.TrimSpace(w.Body.String()) != c.body {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body)
		}
		if w.Header().Get("Content-Type") != "application/json" {
			t.Errorf("%s: content type %q", c.name, w.Header().Get("Content-Type"))
		}
	}
}

func TestDecode(t *testing.T) {
	var v struct{ Text string }
	read := func(body string, limit int64) error {
		return Decode(httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(body)), &v, limit)
	}

	if err := read(`{"text":"hi"}`, 0); err != nil || v.Text != "hi" {
		t.Fatalf("decode: %v %q", err, v.Text)
	}
	if e, ok := errors.AsType[*Error](read(`{`, 0)); !ok || e.Status != http.StatusBadRequest {
		t.Errorf("bad JSON: %v", e)
	}
	if e, ok := errors.AsType[*Error](read(`{"text":"too long"}`, 4)); !ok || e.Status != http.StatusRequestEntityTooLarge {
		t.Errorf("a body over the limit: %v", e)
	}
	if Status(http.StatusBadRequest, nil) != nil {
		t.Error("no error got a status")
	}
	if err := read(``, 0); !errors.Is(err, io.EOF) {
		t.Errorf("empty body: %v", err)
	}
}

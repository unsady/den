package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unsady/den/internal/api"
	"github.com/unsady/den/internal/approve"
	"github.com/unsady/den/internal/chat"
	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/events"
	"github.com/unsady/den/internal/store"
)

type fakeChat struct {
	mu     sync.Mutex
	posted []string
	effort string
}

func (f *fakeChat) Post(_ context.Context, text, session string, files []chat.File) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posted = append(f.posted, text+session)
	for _, file := range files {
		f.posted = append(f.posted, file.Name+":"+string(file.Data))
	}
	return nil
}

func (f *fakeChat) Start(_ context.Context, text string, files []chat.File) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posted = append(f.posted, "new:"+text)
	return "s1", nil
}

func (f *fakeChat) Capture(_ context.Context, text string, files []chat.File) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posted = append(f.posted, "capture:"+text)
	return "s2", nil
}

func (f *fakeChat) Stop(context.Context) bool { return false }

func (f *fakeChat) StopSession(_ context.Context, session string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posted = append(f.posted, "stop:"+session)
	return false
}

func (f *fakeChat) OneMessage(session string) bool { return session == "untouched" }

func (f *fakeChat) Interrupt(ctx context.Context, session string) (bool, bool) {
	return f.StopSession(ctx, session), false
}

func (f *fakeChat) Settle(context.Context, string) error { return nil }

func (f *fakeChat) Retry(_ context.Context, session string) error {
	if session != "s1" {
		return chat.ErrNothingHeld
	}
	return nil
}

func (f *fakeChat) Continue(context.Context, string) error { return nil }

func (f *fakeChat) Compact(_ context.Context, session string) error {
	switch session {
	case "s1":
		return nil
	case "busy":
		return chat.ErrBusy
	}
	return chat.ErrUnknown
}

func (f *fakeChat) Holds(context.Context, string) bool { return false }

func (f *fakeChat) Open(context.Context, string) error { return nil }

func (f *fakeChat) Archive(context.Context, string, bool) error { return nil }

func (f *fakeChat) Jobs(context.Context) ([]chat.Job, error) {
	return []chat.Job{{Name: "news", Title: "News", Model: "Opus", Failed: true, Error: "timed out"}}, nil
}

func (f *fakeChat) Sessions(_ context.Context, shelf store.Shelf, _ string, _ *store.Mark, _ int) ([]store.Session, error) {
	// Search asks for every session; den keeps only s1 here.
	if shelf == store.Everywhere {
		return []store.Session{{ID: "s1", Kind: store.KindChat, Title: "Trip"}}, nil
	}
	return nil, nil
}

func (f *fakeChat) Setup(context.Context) (chat.Setup, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return chat.Setup{Model: chat.Model{Provider: "p", Model: "m", Name: "M", Effort: f.effort, Efforts: []string{"low", "high"}}}, nil
}

func (f *fakeChat) Models(context.Context, string) ([]chat.Model, error) { return nil, nil }

func (f *fakeChat) ChooseModel(context.Context, string, string) error { return nil }

func (f *fakeChat) ChooseEffort(_ context.Context, level string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.effort = level
	return nil
}

func (f *fakeChat) ChooseSecond(context.Context, string, string) error { return nil }

func (f *fakeChat) ChooseSecondEffort(context.Context, string) error { return nil }

type fakeAsker struct {
	answers []string
	rules   []approve.Rule
	hours   []approve.Rule
}

func (f *fakeAsker) Rules() []approve.Rule { return f.rules }

func (f *fakeAsker) Hours() []approve.Rule { return f.hours }

func (f *fakeAsker) Forget(id string) (approve.Rule, bool) {
	for i, r := range f.rules {
		if r.ID() == id {
			f.rules = append(f.rules[:i:i], f.rules[i+1:]...)
			return r, true
		}
	}
	return approve.Rule{}, false
}

func (f *fakeAsker) Pending() []events.Event {
	return []events.Event{{Type: events.Ask, ID: "q1", What: "Send mail"}}
}

func (f *fakeAsker) Answer(id, outcome string) (string, bool) {
	if id != "q1" {
		return "", false
	}
	f.answers = append(f.answers, outcome)
	return "Send mail\n✓ Allowed", true
}

func TestServer(t *testing.T) {
	cfg := config.Config{State: t.TempDir(), Secrets: t.TempDir(), Sessions: t.TempDir(), Space: t.TempDir()}
	hub := &events.Hub{Dir: t.TempDir()}
	c, a := &fakeChat{}, &fakeAsker{}
	var dropped []string
	drop := func(_ context.Context, id string) error {
		if id != "s1" {
			return api.Errorf(http.StatusNotFound, "no session %s", id)
		}
		dropped = append(dropped, id)
		return nil
	}
	stopRun := func(id string) error {
		if id != "r1" {
			return api.Errorf(http.StatusNotFound, "no den run %s goes on", id)
		}
		return nil
	}
	s := New(cfg, c, a, drop, stopRun, hub)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.keep(ctx)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	call := func(method, path, token, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out strings.Builder
		bufio.NewReader(resp.Body).WriteTo(&out)
		return resp.StatusCode, strings.TrimSpace(out.String())
	}

	// Before pairing, nothing gets in.
	if status, _ := call("GET", "/setup", "anything", ""); status != http.StatusUnauthorized {
		t.Fatalf("unpaired: %d", status)
	}

	token, pinned, err := Pair(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(cfg.Secrets, tokenFile)); strings.Contains(string(data), token) {
		t.Fatal("the token is kept as it is")
	}
	if status, _ := call("GET", "/setup", "", ""); status != http.StatusUnauthorized {
		t.Fatalf("no token: %d", status)
	}
	if status, _ := call("GET", "/setup", token+"x", ""); status != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", status)
	}
	if status, body := call("GET", "/setup", token, ""); status != http.StatusOK || !strings.Contains(body, `"name":"M"`) || !strings.Contains(body, `"api":1`) || !strings.Contains(body, `"voice":false`) {
		t.Fatalf("setup: %d %s", status, body)
	}

	// The stream passes what happens.
	req, _ := http.NewRequest("GET", srv.URL+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := bufio.NewScanner(resp.Body)
	lines.Scan()
	if lines.Text() != ": connected" {
		t.Fatalf("first line %q", lines.Text())
	}
	hub.Publish(events.Event{Type: events.Reply, Session: "s1", Text: "Hi"})
	for lines.Scan() && lines.Text() == "" {
	}
	var e events.Event
	if err := json.Unmarshal([]byte(strings.TrimPrefix(lines.Text(), "data: ")), &e); err != nil || e.Text != "Hi" || e.Session != "s1" {
		t.Fatalf("event %q: %v", lines.Text(), err)
	}

	if status, _ := call("POST", "/messages", token, `{"text":"  "}`); status != http.StatusBadRequest {
		t.Fatalf("empty message: %d", status)
	}
	if status, _ := call("POST", "/messages", token, `{"text":"Plan my week"}`); status != http.StatusOK || strings.Join(c.posted, "|") != "Plan my week" {
		t.Fatalf("message: %d %v", status, c.posted)
	}
	if status, _ := call("POST", "/messages", token, `{"text":"","files":[{"name":"a.png","data":"aGk="}]}`); status != http.StatusOK || strings.Join(c.posted, "|") != "Plan my week||a.png:hi" {
		t.Fatalf("file: %d %v", status, c.posted)
	}
	if status, body := call("POST", "/messages", token, `{"text":"Plan my trip","new":true}`); status != http.StatusOK || !strings.Contains(body, `"session":"s1"`) || c.posted[len(c.posted)-1] != "new:Plan my trip" {
		t.Fatalf("new: %d %s %v", status, body, c.posted)
	}
	if status, _ := call("POST", "/messages", token, `{"text":"hi","new":true,"session":"s1"}`); status != http.StatusBadRequest {
		t.Fatalf("new with a session: %d", status)
	}
	if status, body := call("POST", "/messages", token, `{"text":"https://example.com","capture":true}`); status != http.StatusOK || !strings.Contains(body, `"session":"s2"`) || c.posted[len(c.posted)-1] != "capture:https://example.com" {
		t.Fatalf("capture: %d %s %v", status, body, c.posted)
	}

	if status, body := call("POST", "/transcribe", token, "RIFF"); status != http.StatusConflict || !strings.Contains(body, "no speech-to-text") {
		t.Fatalf("transcribe unset: %d %s", status, body)
	}
	if status, _ := call("POST", "/transcribe", token, ""); status != http.StatusBadRequest {
		t.Fatalf("transcribe nothing: %d", status)
	}
	if status, body := call("POST", "/dictations", token, ""); status != http.StatusConflict || !strings.Contains(body, "no speech-to-text") {
		t.Fatalf("dictation unset: %d %s", status, body)
	}
	if status, _ := call("POST", "/dictations/nope/audio", token, "xx"); status != http.StatusNotFound {
		t.Fatalf("audio to no dictation: %d", status)
	}

	if status, body := call("PUT", "/effort", token, `{"effort":"high"}`); status != http.StatusOK || !strings.Contains(body, `"effort":"high"`) {
		t.Fatalf("effort: %d %s", status, body)
	}

	if status, _ := call("POST", "/sessions/s1/retry", token, ""); status != http.StatusOK {
		t.Fatalf("retry: %d", status)
	}
	if status, _ := call("POST", "/sessions/s2/retry", token, ""); status != http.StatusConflict {
		t.Fatalf("retry with nothing held: %d", status)
	}
	// Compacting starts and runs on; a busy session or an unknown one
	// refuses.
	for id, want := range map[string]int{"s1": http.StatusAccepted, "busy": http.StatusConflict, "nope": http.StatusNotFound} {
		if status, body := call("POST", "/sessions/"+id+"/compact", token, ""); status != want {
			t.Fatalf("compact %s: %d %s", id, status, body)
		}
	}
	// The feed keeps where den compacted a session, with no text.
	hub.Publish(events.Event{Type: events.Compacted, Session: "squeezed", Before: 140_000, Context: 11_000})
	hub.Publish(events.Event{Type: events.Context, Session: "squeezed", Context: 12_000})
	if _, body := call("GET", "/sessions/squeezed", token, ""); !strings.Contains(body, `"compacted":{"before":140000,"after":11000}`) || strings.Count(body, `"key"`) != 1 {
		t.Fatalf("a compacted session: %s", body)
	}
	// A phone gives its token for pushes.
	if status, body := call("POST", "/devices", token, `{"token":"ab12"}`); status != http.StatusNoContent {
		t.Errorf("POST /devices = %d %s", status, body)
	}
	if status, _ := call("POST", "/devices", token, `{"token":"<b>"}`); status != http.StatusBadRequest {
		t.Errorf("POST /devices with a bad token = %d", status)
	}
	if data, _ := os.ReadFile(filepath.Join(cfg.State, "push_devices.json")); string(data) != `[{"token":"ab12"}]` {
		t.Errorf("devices = %s", data)
	}

	if status, _ := call("POST", "/runs/r1/stop", token, ""); status != http.StatusOK {
		t.Fatalf("stop a run: %d", status)
	}
	if status, _ := call("POST", "/runs/r2/stop", token, ""); status != http.StatusNotFound {
		t.Fatalf("stop a run that ended: %d", status)
	}
	if status, body := call("POST", "/stop", token, `{"session":"s9"}`); status != http.StatusOK || c.posted[len(c.posted)-1] != "stop:s9" {
		t.Fatalf("stop one session: %d %s %v", status, body, c.posted)
	}

	if status, body := call("GET", "/jobs", token, ""); status != http.StatusOK || !strings.Contains(body, `"failed":true,"error":"timed out"`) {
		t.Fatalf("jobs: %d %s", status, body)
	}

	if err := os.WriteFile(filepath.Join(cfg.Space, "AGENTS.md"), []byte("## User\n\nLives in New York.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if status, body := call("GET", "/memory", token, ""); status != http.StatusOK || !strings.Contains(body, `"user":"Lives in New York."`) || !strings.Contains(body, `"soul":""`) {
		t.Fatalf("memory: %d %s", status, body)
	}
	if status, _ := call("PUT", "/memory", token, `{"user":"Lives in Boston.","version":"old"}`); status != http.StatusConflict {
		t.Fatalf("stale memory: %d", status)
	}

	if err := os.WriteFile(filepath.Join(cfg.Space, "today.md"), []byte("- [ ] Buy oat milk\n- [ ] 9:30 Interview\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	status, got := call("GET", "/today", token, "")
	if status != http.StatusOK || !strings.Contains(got, `"tasks":[{"text":"Buy oat milk","done":false},{"time":"09:30","text":"Interview","done":false}]`) {
		t.Fatalf("today: %d %s", status, got)
	}
	if status, _ := call("PUT", "/today/tasks/0", token, `{"text":"Buy milk","done":true}`); status != http.StatusConflict {
		t.Fatalf("stale tick: %d", status)
	}
	if status, _ := call("PUT", "/today/tasks/x", token, `{"done":true}`); status != http.StatusBadRequest {
		t.Fatalf("bad index: %d", status)
	}
	status, got = call("PUT", "/today/tasks/0", token, `{"text":"Buy oat milk","done":true}`)
	if status != http.StatusOK || !strings.Contains(got, `"done":true`) {
		t.Fatalf("tick: %d %s", status, got)
	}

	if status, _ := call("POST", "/questions/q1", token, `{"answer":"yes"}`); status != http.StatusBadRequest {
		t.Fatalf("unknown answer: %d", status)
	}
	if status, _ := call("POST", "/questions/q1", token, `{"answer":"allow"}`); status != http.StatusOK || a.answers[0] != approve.Allowed {
		t.Fatalf("answer: %d %v", status, a.answers)
	}
	if status, _ := call("POST", "/questions/q2", token, `{"answer":"deny"}`); status != http.StatusGone {
		t.Fatalf("gone question: %d", status)
	}

	rule := approve.Rule{Key: "fetch crm PATCH /api/deals/*", Label: "crm: PATCH /api/deals/*", Source: "crm"}
	a.rules = []approve.Rule{rule}
	hour := approve.Rule{Key: "mail to anna@example.com", Label: "Mail to anna@example.com", Until: time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)}
	a.hours = []approve.Rule{hour}
	status, listed := call("GET", "/rules", token, "")
	if status != http.StatusOK || !strings.Contains(listed, `"id":"`+rule.ID()+`","label":"crm: PATCH /api/deals/*","source":"crm"`) {
		t.Fatalf("rules: %d %s", status, listed)
	}
	if !strings.Contains(listed, `"id":"`+hour.ID()+`","label":"Mail to anna@example.com","added":"0001-01-01T00:00:00Z","until":"2026-12-07T15:00:00Z"`) || strings.Count(listed, `"until"`) != 1 {
		t.Fatalf("hours: %s", listed)
	}
	a.hours = nil
	if status, _ := call("DELETE", "/rules/"+rule.ID(), token, ""); status != http.StatusNoContent || len(a.rules) != 0 {
		t.Fatalf("forget: %d %v", status, a.rules)
	}
	if status, _ := call("DELETE", "/rules/"+rule.ID(), token, ""); status != http.StatusNotFound {
		t.Fatalf("forget again: %d", status)
	}
	if status, body := call("GET", "/rules", token, ""); status != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("no rules: %d %s", status, body)
	}

	if status, _ := call("GET", "/sessions/..", token, ""); status == http.StatusOK {
		t.Fatal("a path outside the sessions was read")
	}
	// A session shows what its journal kept, and one without a journal
	// nothing.
	if status, body := call("GET", "/sessions/s1", token, ""); status != http.StatusOK || !strings.Contains(body, `"text":"Hi"`) {
		t.Fatalf("session: %d %s", status, body)
	}
	if status, body := call("GET", "/sessions/missing", token, ""); status != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("missing session: %d %s", status, body)
	}

	// Asked for pages, a session gives its latest messages first, each page
	// with where the one before it ends.
	hub.Publish(events.Event{Type: events.Reply, Session: "s1", Text: "Two"})
	hub.Publish(events.Event{Type: events.Reply, Session: "s1", Text: "Three", Memory: &events.Memory{Lines: []string{"Calling you by name"}}})
	if _, body := call("GET", "/sessions/s1?limit=1", token, ""); !strings.Contains(body, `"memory":{"lines":["Calling you by name"]}`) {
		t.Fatalf("a reply that changed the memory: %s", body)
	}
	var page struct {
		Messages []struct{ Text string }
		Before   string
	}
	_, body := call("GET", "/sessions/s1?limit=2", token, "")
	if err := json.Unmarshal([]byte(body), &page); err != nil || len(page.Messages) != 2 || page.Messages[0].Text != "Two" || page.Before != "1" {
		t.Fatalf("latest page: %s", body)
	}
	page.Before = ""
	_, body = call("GET", "/sessions/s1?limit=2&before=1", token, "")
	if err := json.Unmarshal([]byte(body), &page); err != nil || len(page.Messages) != 1 || page.Messages[0].Text != "Hi" || page.Before != "" {
		t.Fatalf("first page: %s", body)
	}
	if status, _ := call("GET", "/sessions/s1?limit=x", token, ""); status != http.StatusBadRequest {
		t.Fatalf("bad limit: %d", status)
	}

	// Search finds messages in any session den keeps, the latest first,
	// each with its session.
	hub.Publish(events.Event{Type: events.Reply, Session: "gone", Text: "Three more"})
	var found struct {
		Results []struct {
			Session struct{ ID, Title string }
			Message struct{ Text string }
		}
	}
	_, body = call("GET", "/search?q=three", token, "")
	if err := json.Unmarshal([]byte(body), &found); err != nil || len(found.Results) != 1 || found.Results[0].Session.Title != "Trip" || found.Results[0].Message.Text != "Three" {
		t.Fatalf("search: %s", body)
	}

	if status, _ := call("DELETE", "/sessions/s1?untouched", token, ""); status != http.StatusConflict || len(dropped) != 0 {
		t.Fatalf("delete of a session with more: %d %v", status, dropped)
	}
	if status, _ := call("DELETE", "/sessions/s1", token, ""); status != http.StatusOK || strings.Join(dropped, "|") != "s1" {
		t.Fatalf("delete: %d %v", status, dropped)
	}
	if status, _ := call("DELETE", "/sessions/missing", token, ""); status != http.StatusNotFound {
		t.Fatalf("delete missing: %d", status)
	}

	// Results wait for an app that was away.
	hub.Publish(events.Event{Type: events.Result, Title: "⏰ morning", Text: "Three things"})
	deadline := time.Now().Add(time.Second)
	for {
		if _, body := call("GET", "/results", token, ""); strings.Contains(body, "Three things") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the result was not kept")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A run going on shows in the setup of an app that comes back, and is
	// gone once it ends.
	waitSetup := func(want string, has bool) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for {
			if _, body := call("GET", "/setup", token, ""); strings.Contains(body, want) == has {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("setup has %q: %v", want, !has)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	hub.Publish(events.Event{Type: events.Run, Session: "s1", Runs: []events.Progress{{Kind: "den map", Label: "Sort", Done: 3, Total: 9}}})
	waitSetup(`"runs":{"s1":[{"kind":"den map","label":"Sort"`, true)
	hub.Publish(events.Event{Type: events.Run, Session: "s1"})
	waitSetup(`"runs":{}`, true)

	// Another device pairs beside the first, and unpairing shuts both out,
	// and stops the pushes to their phones.
	again, pinnedAgain, _ := Pair(cfg)
	if pinnedAgain != pinned {
		t.Fatalf("another device got another pin: %s, %s", pinned, pinnedAgain)
	}
	for _, device := range []string{token, again} {
		if status, _ := call("GET", "/setup", device, ""); status != http.StatusOK {
			t.Fatalf("paired device: %d", status)
		}
	}
	if err := Unpair(cfg); err != nil {
		t.Fatal(err)
	}
	for _, device := range []string{token, again} {
		if status, _ := call("GET", "/setup", device, ""); status != http.StatusUnauthorized {
			t.Fatalf("after unpair: %d", status)
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.State, "push_devices.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the phones stay after unpair: %v", err)
	}

	// After unpairing, den has a new certificate, so the old links' pin
	// matches nothing.
	if _, fresh, _ := Pair(cfg); fresh == pinned {
		t.Fatal("the certificate stays after unpair")
	}
}

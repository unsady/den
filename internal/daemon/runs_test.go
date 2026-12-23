package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/events"
	"github.com/unsady/den/internal/store"
)

// The CLI asks den's socket which sessions are job runs, so the nightly
// review leaves them out.
func TestJobRunsRoute(t *testing.T) {
	cfg := config.Config{State: t.TempDir()}
	db, err := store.Open(filepath.Join(cfg.State, store.File))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	for _, s := range []store.Session{
		{ID: "run", Kind: store.KindJob, Job: "news"},
		{ID: "tidy", Kind: store.KindJob, Job: tidyJob},
		{ID: "chat", Kind: store.KindChat},
	} {
		if err := db.AddSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.SetArchived(ctx, "run", true); err != nil {
		t.Fatal(err)
	}

	d := &daemon{ctx: ctx, cfg: cfg, db: db}
	for path, want := range map[string][]string{
		"/sessions/runs":     {"run", "tidy"},
		"/sessions/runs?own": {"tidy"},
	} {
		rec := httptest.NewRecorder()
		d.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", path, rec.Code, rec.Body)
		}

		var ids []string
		if err := json.Unmarshal(rec.Body.Bytes(), &ids); err != nil {
			t.Fatal(err)
		}
		slices.Sort(ids)
		if !slices.Equal(ids, want) {
			t.Errorf("%s: want %v, got %v", path, want, ids)
		}
	}
}

// A run's line leaves the app as soon as the run ends, before den tells the
// agent what came of it, not at the next edit of the progress.
func TestRunLineLeavesWhenTheRunEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	hub := &events.Hub{}
	d := &daemon{
		ctx:      ctx,
		cfg:      config.Config{State: t.TempDir(), Secrets: t.TempDir()},
		events:   hub,
		runs:     map[string]*backgroundRun{},
		runsWake: make(chan struct{}, 1),
	}
	defer func() {
		cancel()
		d.wg.Wait()
	}()
	seen, stop := hub.Listen()
	defer stop()

	next := func() events.Event {
		t.Helper()
		select {
		case e := <-seen:
			return e
		case <-time.After(2 * time.Second):
			t.Fatal("no event")
			return events.Event{}
		}
	}

	d.runStarted("r1", &backgroundRun{kind: mapKind, session: "chat", label: "flash", total: 3})
	if e := next(); e.Type != events.Run || e.Session != "chat" || len(e.Runs) != 1 {
		t.Fatalf("start: %+v", e)
	}

	d.runEnded("r1")
	if e := next(); e.Type != events.Run || e.Session != "chat" || len(e.Runs) != 0 {
		t.Fatalf("end: %+v", e)
	}
}

// A session's runs go to the app one by one, the oldest first.
func TestSessionRuns(t *testing.T) {
	now := time.Date(2026, 12, 21, 14, 5, 0, 0, time.Local)
	runs := sessionRuns(map[string]*backgroundRun{
		"b": {kind: runKind, session: "s1", label: "Fetch the reviews", started: now.Add(time.Minute)},
		"a": {kind: mapKind, session: "s1", label: "Sort the job ads", started: now, done: 3, total: 9},
	})
	want := []events.Progress{
		{Kind: mapKind, Label: "Sort the job ads", Started: now, Done: 3, Total: 9},
		{Kind: runKind, Label: "Fetch the reviews", Started: now.Add(time.Minute)},
	}
	if !slices.Equal(runs["s1"], want) {
		t.Errorf("runs %+v, want %+v", runs["s1"], want)
	}
}

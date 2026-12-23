package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unsady/den/internal/chat"
	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/events"
	"github.com/unsady/den/internal/store"
	"github.com/unsady/den/internal/usage"
)

// runDaemon is a daemon with a chat session s1 and a job's session j1,
// whose den runs write their logs under a home of the test's own.
func runDaemon(t *testing.T) (*daemon, context.CancelFunc) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	cfg := config.Config{State: t.TempDir(), Secrets: t.TempDir()}
	db, err := store.Open(filepath.Join(cfg.State, store.File))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	for _, s := range []store.Session{{ID: "s1", Kind: store.KindChat}, {ID: "j1", Kind: store.KindJob, Job: "news"}} {
		if err := db.AddSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	d := &daemon{
		ctx:      ctx,
		cfg:      cfg,
		db:       db,
		events:   &events.Hub{},
		runs:     map[string]*backgroundRun{},
		runsWake: make(chan struct{}, 1),
		reports:  reports{open: map[string]int{}, held: map[string][]report{}},
	}
	d.chat = chat.New(cfg, d, usage.Open(cfg.State), db)
	t.Cleanup(func() {
		cancel()
		d.wg.Wait()
	})
	return d, cancel
}

// call sends a request to the daemon's routes and decodes its answer.
func call(t *testing.T, d *daemon, method, path string, in, out any) {
	t.Helper()
	body, _ := json.Marshal(in)
	rec := httptest.NewRecorder()
	d.routes().ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(body)))
	if rec.Code >= 300 {
		t.Fatalf("%s %s: status %d: %s", method, path, rec.Code, rec.Body)
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
}

// startRun starts command as a den run of session, titled as the command.
func startRun(t *testing.T, d *daemon, session, command string) RunReply {
	t.Helper()
	var reply RunReply
	call(t, d, http.MethodPost, "/run", RunRequest{Title: command, Command: command, Dir: t.TempDir(), Session: session}, &reply)
	return reply
}

// told waits until s1 has n messages from den, and returns them.
func told(t *testing.T, d *daemon, n int) []store.Message {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		inbox, err := d.db.Inbox(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(inbox) >= n {
			return inbox
		}
		if time.Now().After(deadline) {
			t.Fatalf("den told %d messages, want %d: %+v", len(inbox), n, inbox)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Two runs that end at different times each tell the session, with how
// the command ended and the end of its output.
func TestRunTellsTheSession(t *testing.T) {
	d, _ := runDaemon(t)

	slow := startRun(t, d, "s1", "sleep 0.5; echo two")
	fast := startRun(t, d, "s1", "echo one; exit 3")
	if slow.ID == "" || fast.ID == "" || slow.Here {
		t.Fatalf("replies %+v, %+v", slow, fast)
	}

	inbox := told(t, d, 2)
	for i, want := range []string{"den run " + fast.ID + ", \"echo one; exit 3\", failed with exit code 3", "den run " + slow.ID + ", \"sleep 0.5; echo two\", ended"} {
		m := inbox[i]
		if m.Session != "s1" || !strings.Contains(m.Text, want) || m.Notice == "" {
			t.Errorf("message %d: %+v, want one with %q", i, m, want)
		}
	}
	if !strings.Contains(inbox[0].Text, "\none\n") || !strings.Contains(inbox[1].Text, "\ntwo\n") {
		t.Errorf("the messages do not quote the output: %q, %q", inbox[0].Text, inbox[1].Text)
	}
	if !strings.Contains(inbox[1].Text, slow.Log) {
		t.Errorf("the message does not name the log %s: %q", slow.Log, inbox[1].Text)
	}
}

// A run that den runs goes on in the list until it is stopped, and the
// session hears it stopped.
func TestRunStop(t *testing.T) {
	d, _ := runDaemon(t)
	run := startRun(t, d, "s1", "sleep 30")

	var list []RunInfo
	call(t, d, http.MethodGet, "/run", nil, &list)
	if len(list) != 1 || list[0].ID != run.ID || list[0].Title != "sleep 30" {
		t.Fatalf("list %+v", list)
	}

	call(t, d, http.MethodPost, "/run/stop", map[string]string{"id": run.ID}, nil)
	if m := told(t, d, 1)[0]; !strings.Contains(m.Text, "was stopped as asked") {
		t.Fatalf("message %q", m.Text)
	}
	call(t, d, http.MethodGet, "/run", nil, &list)
	if len(list) != 0 {
		t.Fatalf("a stopped run is still listed: %+v", list)
	}
}

// A run the user stops in an app tells the session that they did.
func TestRunStopByUser(t *testing.T) {
	d, _ := runDaemon(t)
	run := startRun(t, d, "s1", "sleep 30")

	if err := d.stopRun(run.ID, "by the user"); err != nil {
		t.Fatal(err)
	}
	if m := told(t, d, 1)[0]; !strings.Contains(m.Text, "was stopped by the user, after") {
		t.Fatalf("message %q", m.Text)
	}
	if err := d.stopRun(run.ID, "by the user"); err == nil {
		t.Error("a run that ended stops again")
	}
}

// TestMain stands in for den when a test's daemon runs it as the agent:
// a den map that goes on until it is stopped.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "map" {
		time.Sleep(30 * time.Second)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// A den map run the user stops in an app tells the session that they did,
// and that its answers are kept.
func TestMapStopByUser(t *testing.T) {
	d, _ := runDaemon(t)
	d.grants = map[string]MapRequest{}
	seen, stop := d.events.Listen()
	defer stop()
	go d.mapLater(MapRequest{Title: "Sort the job ads", Session: "s1", Items: 9, Dir: t.TempDir()}, "den map: 9 items with p/m", nil)

	var id string
	for id == "" {
		select {
		case e := <-seen:
			if len(e.Runs) > 0 {
				id = e.Runs[0].ID
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the run does not show")
		}
	}
	if err := d.stopRun(id, "by the user"); err != nil {
		t.Fatal(err)
	}
	if m := told(t, d, 1)[0]; !strings.Contains(m.Text, "was stopped by the user. With --resume") {
		t.Fatalf("message %q", m.Text)
	}
}

// A run that den's restart stops tells the session, for its first turn
// after den starts again.
func TestRunStoppedByRestart(t *testing.T) {
	d, stop := runDaemon(t)
	startRun(t, d, "s1", "sleep 30")

	stop()
	d.wg.Wait()
	if m := told(t, d, 1)[0]; !strings.Contains(m.Text, "was stopped when den restarted") {
		t.Fatalf("message %q", m.Text)
	}
}

// A job's agent runs the command itself: the job's reply needs its result.
func TestRunInAJob(t *testing.T) {
	d, _ := runDaemon(t)
	if reply := startRun(t, d, "j1", "sleep 30"); !reply.Here || reply.ID != "" {
		t.Fatalf("reply %+v, want the agent to run it", reply)
	}
}

// den refuses a run with no title, which the user would see as a bare
// command.
func TestRunNeedsTitle(t *testing.T) {
	d, _ := runDaemon(t)
	body, _ := json.Marshal(RunRequest{Command: "sleep 1", Dir: t.TempDir(), Session: "s1"})
	rec := httptest.NewRecorder()
	d.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/run", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
}

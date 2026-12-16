package daemon

import (
	"testing"

	"github.com/unsady/den/internal/events"
	"github.com/unsady/den/internal/jobs"
)

func TestSilent(t *testing.T) {
	job := jobs.Job{Name: "news"}
	run := jobs.Run{Job: "news", Output: "Three new posts."}

	if silent(job, run, false) {
		t.Error("a reply with text was silent")
	}
	if !silent(job, run, true) {
		t.Error("a SILENT run had something to send")
	}
	if !silent(job, jobs.Run{Job: "news"}, false) {
		t.Error("an empty reply had something to send")
	}
	if !silent(jobs.Job{Name: "news", Silent: true}, run, false) {
		t.Error("a silent job had something to send")
	}

	// A failure always reaches the user.
	if silent(job, jobs.Run{Job: "news", Error: "timed out"}, true) {
		t.Error("a failed SILENT run was silent")
	}
}

func TestDeliverQuiet(t *testing.T) {
	// A SILENT run sends nothing, so deliver needs neither Telegram nor the
	// chat.
	d := &daemon{}
	run := jobs.Run{Job: "news", Output: "Three new posts."}

	if d.deliver(jobs.Job{Name: "news", Title: "News"}, run, true, nil) {
		t.Error("a SILENT run was delivered")
	}
}

func TestDeliverQuietMemory(t *testing.T) {
	// A SILENT run that left lines on the memory shows them in the apps
	// only, with no push.
	hub := &events.Hub{}
	got, stop := hub.Listen()
	defer stop()
	d := &daemon{events: hub}
	run := jobs.Run{Job: "news", SessionID: "s1", Output: "SILENT"}

	if d.deliver(jobs.Job{Name: "news", Title: "News"}, run, true, &events.Memory{Lines: []string{"Noted the trip"}}) {
		t.Error("a SILENT run was delivered")
	}
	select {
	case e := <-got:
		if e.Type != events.Result || e.Session != "s1" || e.Text != "" || !e.Muted || e.Memory == nil {
			t.Errorf("event %+v", e)
		}
	default:
		t.Fatal("no event")
	}

	// A changed memory without lines shows nothing, as in the chat.
	d.deliver(jobs.Job{Name: "news", Title: "News"}, run, true, &events.Memory{})
	select {
	case e := <-got:
		t.Errorf("unexpected event %+v", e)
	default:
	}
}

package runner

import (
	"encoding/json"
	"testing"

	"github.com/unsady/den/internal/acp"
)

func TestStep(t *testing.T) {
	cases := []struct {
		raw, title string
		want       Step
	}{
		{`{"rawInput":{"command":"ls -la"}}`, "Running", Step{Line: "Running ls -la"}},
		{`{"rawInput":{"command":"git commit -am x","description":" Saving notes "}}`, "Running", Step{Line: "Running git commit -am x", Description: "Saving notes"}},
		{`{"rawInput":{"path":"notes/todo.md"}}`, "Reading", Step{Line: "Reading notes/todo.md"}},
		{`{"rawInput":{"url":"https://example.com"}}`, "Fetching", Step{Line: "Fetching https://example.com"}},
		{`{"rawInput":{"query":"flights"}}`, "Searching", Step{Line: "Searching flights"}},
		{`{}`, "Thinking", Step{Line: "Thinking"}},
	}
	for _, c := range cases {
		ev := acp.Event{Title: c.title, Raw: json.RawMessage(c.raw)}
		if got := step(ev); got != c.want {
			t.Errorf("step(%s) = %+v, want %+v", c.raw, got, c.want)
		}
	}
}

func TestTail(t *testing.T) {
	tl := &tail{limit: 8}
	tl.Write([]byte("hello "))
	tl.Write([]byte("world"))
	if got := tl.String(); got != "lo world" {
		t.Errorf("tail = %q", got)
	}
	if got := lastLine("one\ntwo\n\n"); got != "two" {
		t.Errorf("lastLine = %q", got)
	}
}

func TestUnsaid(t *testing.T) {
	cases := []struct {
		reply, text string
		silent      bool
	}{
		{"SILENT", "", true},
		{"  SILENT\n", "", true},
		{"Checked the inbox.\nSILENT", "Checked the inbox.", true},
		{"Got it.\n\n  SILENT  ", "Got it.", true},
		{"Reply with SILENT when there is nothing.", "Reply with SILENT when there is nothing.", false},
		{"SILENT\nThree new posts.", "SILENT\nThree new posts.", false},
		{"Silent", "Silent", false},
		{"", "", false},
	}
	for _, c := range cases {
		if text, silent := Unsaid(c.reply); text != c.text || silent != c.silent {
			t.Errorf("Unsaid(%q) = %q, %v; want %q, %v", c.reply, text, silent, c.text, c.silent)
		}
	}
}

package sessions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const index = `{"op":"put","id":"abc","role":"root","title":"","created":1794165718796}
{"op":"put","id":"abc","role":"root","title":"Plan the trip","created":1794165718796,"updated":1794165718796}
{"op":"put","id":"kid","role":"subagent","title":"child","created":1794165718796}
{"op":"put","id":"gone","role":"root","title":"deleted","created":1794165718796}
{"op":"del","id":"gone"}
`

const sessionLog = `{"kind":"session_created","workspace":"/home/agent/space"}
{"kind":"item","type":"user","ts":1794165718796,"data":{"text":"Plan a trip to Lisbon"}}
{"kind":"item","type":"assistant","ts":1794165718900,"data":{"text":"Checking flights."}}
{"kind":"item","type":"tool_call","ts":1794165719000,"data":{"tool_name":"shell","arguments_json":"{\"command\":\"ls\\n -la\"}"}}
{"kind":"item","type":"tool_result","ts":1794165719100,"data":{"text":"HUGE OUTPUT"}}
{"kind":"item","type":"steering","ts":1794165719150,"data":{"text":"Only by train"}}
{"kind":"item","type":"steering","ts":1794165719160,"data":{"text":"Resuming from unexpected session interruption."}}
{"kind":"item","type":"assistant","ts":1794165719200,"data":{"text":"Here is the plan."}}
`

func TestExport(t *testing.T) {
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	archive := filepath.Join(root, "archive")

	write(t, filepath.Join(sessionsDir, "index.jsonl"), index)
	for _, id := range []string{"abc", "kid", "gone"} {
		write(t, filepath.Join(sessionsDir, id, "log.jsonl"), sessionLog)
	}

	stats, err := Export(sessionsDir, archive, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Written != 1 {
		t.Fatalf("want one root session written, got %+v", stats)
	}

	files, _ := filepath.Glob(filepath.Join(archive, "*", "*", "*.md"))
	if len(files) != 1 || !strings.Contains(files[0], "plan-the-trip-abc.md") {
		t.Fatalf("files: %v", files)
	}

	data, _ := os.ReadFile(files[0])
	doc := string(data)
	for _, want := range []string{"# Plan the trip", "user\n\nPlan a trip to Lisbon", "Checking flights.", "- `shell: ls -la`", "user\n\nOnly by train", "Here is the plan."} {
		if !strings.Contains(doc, want) {
			t.Errorf("missing %q in:\n%s", want, doc)
		}
	}
	if strings.Contains(doc, "Resuming from") {
		t.Error("fx's own steering must not be exported as the user's")
	}
	if strings.Contains(doc, "HUGE OUTPUT") {
		t.Error("tool output must not be exported")
	}

	if stats, _ := Export(sessionsDir, archive, nil, false); stats.Written != 0 || stats.Unchanged != 1 {
		t.Errorf("second export should change nothing: %+v", stats)
	}

	// A session exported again keeps its file.
	if stats, _ := Export(sessionsDir, archive, nil, true); stats.Written != 1 {
		t.Errorf("forced export: %+v", stats)
	}
	if _, err := os.Stat(files[0]); err != nil {
		t.Fatalf("a re-exported session lost its file: %v", err)
	}

	// A job run moves to the jobs folder.
	if stats, _ := Export(sessionsDir, archive, map[string]bool{"abc": true}, false); stats.Written != 1 {
		t.Errorf("job export: %+v", stats)
	}
	moved, _ := filepath.Glob(filepath.Join(archive, "jobs", "*", "*", "*.md"))
	if len(moved) != 1 {
		t.Fatalf("job runs: %v", moved)
	}
	if _, err := os.Stat(files[0]); !os.IsNotExist(err) {
		t.Errorf("a job run kept its old file: %v", err)
	}

	// An unreadable log is left out, and the rest still export.
	if err := os.Remove(filepath.Join(sessionsDir, "abc", "log.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(sessionsDir, "abc", "log.jsonl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if stats, err := Export(sessionsDir, archive, nil, false); err != nil || stats.Failed != 1 {
		t.Errorf("export with an unreadable log: %+v, %v", stats, err)
	}

	// A session fx deleted loses its file.
	write(t, filepath.Join(sessionsDir, "index.jsonl"), index+`{"op":"put","id":"new","role":"root","title":"Next","created":1794165718796}
{"op":"del","id":"abc"}
`)
	write(t, filepath.Join(sessionsDir, "new", "log.jsonl"), sessionLog)
	if stats, _ := Export(sessionsDir, archive, nil, false); stats.Removed != 1 || stats.Written != 1 {
		t.Errorf("export after a delete: %+v", stats)
	}
	if _, err := os.Stat(moved[0]); !os.IsNotExist(err) {
		t.Errorf("a deleted session kept its file: %v", err)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRenderDropsSupersededTurns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.jsonl")
	write(t, path, `{"kind":"turn_started","turn":1}
{"kind":"item","turn":1,"type":"user","ts":1794165718796,"data":{"text":"Use the tidy skill."}}
{"kind":"item","turn":1,"type":"superseded","data":{}}
{"kind":"turn_interrupted","turn":1,"reason":"failed"}
{"kind":"turn_started","turn":2}
{"kind":"item","turn":2,"type":"user","ts":1794165718800,"data":{"text":"Use the tidy skill."}}
{"kind":"item","turn":2,"type":"assistant","ts":1794165718900,"data":{"text":"Done."}}
`)

	doc, users, err := render(path, indexEntry{ID: "abc", Title: "Tidy"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if users != 1 || strings.Count(doc, "Use the tidy skill.") != 1 {
		t.Errorf("a superseded turn must be left out, got %d users:\n%s", users, doc)
	}
}

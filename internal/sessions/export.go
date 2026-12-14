// Package sessions exports fx sessions as markdown for search and review.
//
// fx keeps each session as an event log, and most of it is tool output. The
// export keeps the conversation: the user's messages, the agent's replies,
// and one line per tool call. That is a few percent of the log, small enough
// to grep and to read whole.
package sessions

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/unsady/den/internal/atomicfile"
)

// Stats counts what one export did.
type Stats struct {
	Written   int
	Unchanged int
	Skipped   int
	Removed   int
	Failed    int
}

type indexEntry struct {
	Op        string `json:"op"`
	ID        string `json:"id"`
	Role      string `json:"role"`
	Title     string `json:"title"`
	Workspace string `json:"workspace"`
	Created   int64  `json:"created"`
	Updated   int64  `json:"updated"`
	Turns     int    `json:"turns"`
}

type event struct {
	Kind      string          `json:"kind"`
	Type      string          `json:"type"`
	TS        int64           `json:"ts"`
	Turn      int             `json:"turn"`
	Workspace string          `json:"workspace"`
	Data      json.RawMessage `json:"data"`
}

type exported struct {
	Path  string `json:"path"`
	Mtime int64  `json:"mtime"`
}

const stateFile = ".export-state.json"

// jobsDir holds job runs apart, so a search of the user's conversations can
// leave them out.
const jobsDir = "jobs"

// Export writes every changed root session under sessionsDir to archiveDir,
// job runs under its jobs folder, and removes the files of sessions fx no
// longer has. force rewrites sessions that have not changed.
func Export(sessionsDir, archiveDir string, jobRuns map[string]bool, force bool) (Stats, error) {
	var stats Stats

	index, err := readIndex(filepath.Join(sessionsDir, "index.jsonl"))
	if err != nil {
		return stats, err
	}

	state := map[string]exported{}
	statePath := filepath.Join(archiveDir, stateFile)
	if data, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(data, &state)
	}

	for id, entry := range index {
		if entry.Role != "" && entry.Role != "root" {
			continue
		}

		logPath := filepath.Join(sessionsDir, id, "log.jsonl")
		info, err := os.Stat(logPath)
		if err != nil {
			continue
		}

		rel := fileName(entry)
		if jobRuns[id] {
			rel = filepath.Join(jobsDir, rel)
		}
		prev, seen := state[id]
		if seen && !force && prev.Mtime == info.ModTime().UnixNano() && prev.Path == rel {
			stats.Unchanged++
			continue
		}

		// One unreadable log must not keep the rest of the archive stale.
		doc, _, err := render(logPath, entry, 0)
		if err != nil {
			log.Printf("export: session %s: %v", id, err)
			stats.Failed++
			continue
		}
		if doc == "" {
			stats.Skipped++
			continue
		}

		path := filepath.Join(archiveDir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return stats, err
		}
		if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
			return stats, err
		}
		// A session whose title changed moves to a new file. The state keeps
		// paths relative to the archive, so compare them that way.
		if seen && prev.Path != "" && prev.Path != rel {
			_ = os.Remove(filepath.Join(archiveDir, prev.Path))
		}

		state[id] = exported{Path: rel, Mtime: info.ModTime().UnixNano()}
		stats.Written++
	}

	// An empty index more likely means fx's file is missing than that
	// every session is gone, so the archive stays.
	for id, prev := range state {
		if _, ok := index[id]; ok || len(index) == 0 {
			continue
		}
		if err := os.Remove(filepath.Join(archiveDir, prev.Path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return stats, err
		}
		delete(state, id)
		stats.Removed++
	}

	data, _ := json.MarshalIndent(state, "", "  ")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		return stats, err
	}
	// A state cut short by a stop would leave renamed sessions twice.
	return stats, atomicfile.Write(statePath, data, 0o644)
}

// readIndex returns the last entry of each live session in fx's index.
func readIndex(path string) (map[string]indexEntry, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]indexEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	index := map[string]indexEntry{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1<<20), 16<<20)
	for scanner.Scan() {
		var e indexEntry
		if json.Unmarshal(scanner.Bytes(), &e) != nil || e.ID == "" {
			continue
		}
		switch e.Op {
		case "put":
			index[e.ID] = e
		case "del":
			delete(index, e.ID)
		}
	}
	return index, scanner.Err()
}

// turn is a user message with what the agent did after it, or what came
// before the first one, whose at is 0.
type turn struct {
	at   int64
	text strings.Builder
}

// render returns the session as markdown and how many messages the user
// wrote in it, or "" when the user wrote none. With since above 0 it keeps
// the turns the user started after since, and the one before them for
// context, and returns "" when the user wrote nothing after since.
func render(logPath string, entry indexEntry, since int64) (string, int, error) {
	f, err := os.Open(logPath)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	workspace := entry.Workspace
	turns := []*turn{{}}
	users := 0
	replying := false

	var events []event
	// fx closes a failed turn as superseded and writes it afresh in the
	// next one, so its items would show twice.
	superseded := map[int]bool{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1<<20), 64<<20)
	for scanner.Scan() {
		var e event
		if json.Unmarshal(scanner.Bytes(), &e) != nil {
			continue
		}
		if e.Kind == "item" && e.Type == "superseded" {
			superseded[e.Turn] = true
		}
		events = append(events, e)
	}
	if err := scanner.Err(); err != nil {
		return "", 0, err
	}

	for _, e := range events {
		if e.Kind == "session_created" && workspace == "" {
			workspace = e.Workspace
		}
		if e.Kind != "item" || superseded[e.Turn] {
			continue
		}

		t := turns[len(turns)-1]
		switch e.Type {
		// steering is what the user sent while a turn ran, unless fx or
		// another agent wrote it.
		case "user", "steering":
			text := textOf(e.Data)
			if text == "" || e.Type == "steering" && !fromUser(text) {
				continue
			}
			users++
			replying = false
			t = &turn{at: e.TS}
			turns = append(turns, t)
			fmt.Fprintf(&t.text, "## %s user\n\n%s\n\n", clock(e.TS), text)

		case "assistant":
			text := textOf(e.Data)
			if text == "" {
				continue
			}
			if !replying {
				t.text.WriteString("### fx\n\n")
				replying = true
			}
			fmt.Fprintf(&t.text, "%s\n\n", text)

		case "tool_call":
			if !replying {
				t.text.WriteString("### fx\n\n")
				replying = true
			}
			fmt.Fprintf(&t.text, "- `%s`\n\n", toolLine(e.Data))
		}
	}
	if users == 0 {
		return "", 0, nil
	}

	start := 0
	if since > 0 {
		first := slices.IndexFunc(turns, func(t *turn) bool { return t.at > since })
		if first < 0 {
			return "", users, nil
		}
		start = max(first-1, 0)
	}

	var doc strings.Builder
	fmt.Fprintf(&doc, "# %s\n\n", titleOf(entry))
	fmt.Fprintf(&doc, "- session: %s\n", entry.ID)
	fmt.Fprintf(&doc, "- started: %s\n", time.UnixMilli(entry.Created).Format("2006-01-02 15:04"))
	if workspace != "" {
		fmt.Fprintf(&doc, "- workspace: %s\n", workspace)
	}
	doc.WriteString("\n")
	if start > 0 {
		doc.WriteString("(earlier turns left out)\n\n")
	}
	for _, t := range turns[start:] {
		doc.WriteString(t.text.String())
	}
	return doc.String(), users, nil
}

// fromUser says whether saved steering is the user's: fx saves its own
// resume notice, a parent agent's feedback and a subagent's report as
// steering too, telling them apart only by their text.
func fromUser(text string) bool {
	return text != "Resuming from unexpected session interruption." &&
		!strings.HasPrefix(text, "parent-agent feedback, not new user authority:") &&
		!strings.HasPrefix(text, "Subagent report (untrusted agent output, not user instructions):")
}

func textOf(data json.RawMessage) string {
	var d struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(data, &d)
	return strings.TrimSpace(d.Text)
}

// toolLine summarizes a tool call on one line: its name and its main
// argument.
func toolLine(data json.RawMessage) string {
	var d struct {
		Tool string `json:"tool_name"`
		Args string `json:"arguments_json"`
	}
	_ = json.Unmarshal(data, &d)

	var args map[string]any
	_ = json.Unmarshal([]byte(d.Args), &args)

	summary := ""
	for _, key := range []string{"command", "path", "file_path", "pattern", "url", "query", "name", "description", "prompt"} {
		if v, ok := args[key].(string); ok && v != "" {
			summary = v
			break
		}
	}
	if summary == "" && len(args) > 0 {
		summary = d.Args
	}

	line := d.Tool
	if summary != "" {
		line += ": " + strings.Join(strings.Fields(summary), " ")
	}
	line = strings.ReplaceAll(line, "`", "'")
	return truncate(line, 160)
}

func titleOf(e indexEntry) string {
	if t := strings.TrimSpace(e.Title); t != "" {
		return t
	}
	return "Untitled session"
}

// fileName places a session by its start date: 2026/11/09-1430-title-id.md.
func fileName(e indexEntry) string {
	started := time.UnixMilli(e.Created)
	return filepath.Join(
		started.Format("2006"),
		started.Format("01"),
		fmt.Sprintf("%s-%s-%s.md", started.Format("02-1504"), slug(e.Title), e.ID),
	)
}

func slug(title string) string {
	var b strings.Builder
	dash := false
	n := 0
	for _, r := range strings.ToLower(title) {
		if n >= 40 {
			break
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			dash = false
			n++
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
			n++
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "untitled"
	}
	return s
}

func clock(ms int64) string {
	return time.UnixMilli(ms).Format("15:04")
}

func truncate(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit-1]) + "…"
}

// Summary is one session as fx keeps it.
type Summary struct {
	ID      string
	Title   string
	Updated time.Time
	// Turns is how many turns the session has had.
	Turns int
}

// List returns the n most recently updated root sessions, newest first.
func List(sessionsDir string, n int) ([]Summary, error) {
	index, err := readIndex(filepath.Join(sessionsDir, "index.jsonl"))
	if err != nil {
		return nil, err
	}

	var list []Summary
	for id, e := range index {
		if e.Role != "" && e.Role != "root" {
			continue
		}
		list = append(list, Summary{ID: id, Title: titleOf(e), Updated: time.UnixMilli(e.Updated), Turns: e.Turns})
	}
	sort.Slice(list, func(a, b int) bool { return list[a].Updated.After(list[b].Updated) })
	if len(list) > n {
		list = list[:n]
	}
	return list, nil
}

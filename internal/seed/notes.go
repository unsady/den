package seed

import (
	"cmp"
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/proc"
)

// describeLimit caps a note's description in the index, so one long line
// does not crowd the rules every session reads.
const describeLimit = 120

// longNote is the word count from which the index gives a note's size, so a
// session searches such a note rather than reads it whole.
const longNote = 1500

// The record separator starts each note in listNotes' output.
const separator = "\x1e"

// listNotes prints each note, but those about skills, as the separator, its
// path, its word count, and its first bytes. It runs as the agent, so a link
// the agent put among its notes reaches only what the agent may read itself.
const listNotes = `cd "$1" && [ -d notes ] || exit 0
find notes -name '*.md' -type f ! -path 'notes/skills/*' ! -path notes/README.md -exec sh -c 'for f; do printf "\036%s\n%s\n" "$f" "$(wc -w < "$f")"; head -c 2048 -- "$f"; done' sh {} +`

// Note is one of the agent's notes, but those about skills.
type Note struct {
	// Path is the note's path in the space, such as notes/trips.md.
	Path  string
	Words int
	// Description is the one in the note's frontmatter, empty when it has
	// none, and Heading its first heading.
	Description string
	Heading     string
}

// Notes lists the notes in the space, by path.
func Notes(cfg config.Config) ([]Note, error) {
	if cfg.Space == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd, err := proc.Command(ctx, cfg, "/bin/sh", "-c", listNotes, "notes", cfg.Space)
	if err != nil {
		return nil, err
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing notes: %w", err)
	}

	var notes []Note
	for _, record := range strings.Split(string(out), separator)[1:] {
		path, rest, _ := strings.Cut(record, "\n")
		count, head, _ := strings.Cut(rest, "\n")
		words, _ := strconv.Atoi(strings.TrimSpace(count))
		notes = append(notes, Note{Path: path, Words: words, Description: description(head), Heading: heading(head)})
	}
	sort.Slice(notes, func(a, b int) bool { return notes[a].Path < notes[b].Path })
	return notes, nil
}

// notesIndex lists the notes in the space with what each holds, as a
// section of ~/.fx/AGENTS.md. It is empty when there are no notes.
func notesIndex(cfg config.Config) (string, error) {
	notes, err := Notes(cfg)
	if err != nil || len(notes) == 0 {
		return "", err
	}

	lines := make([]string, 0, len(notes))
	for _, n := range notes {
		line := "- " + n.Path
		if n.Words >= longNote {
			line += fmt.Sprintf(" (%d words)", n.Words)
		}
		if about := describe(n); about != "" {
			line += ": " + about
		}
		lines = append(lines, line)
	}
	return "\n## Notes\n\nWhat each note in `~/space/notes` holds:\n\n" + strings.Join(lines, "\n") + "\n", nil
}

// describe returns what a note holds: its description, or else its first
// heading, on one line and cut to describeLimit.
func describe(n Note) string {
	about := strings.Join(strings.Fields(cmp.Or(n.Description, n.Heading)), " ")
	if runes := []rune(about); len(runes) > describeLimit {
		about = strings.TrimSpace(string(runes[:describeLimit])) + "…"
	}
	return about
}

// description returns the description in a note's frontmatter.
func description(note string) string {
	rest, ok := strings.CutPrefix(note, "---\n")
	if !ok {
		return ""
	}
	front, _, _ := strings.Cut(rest, "\n---")
	for line := range strings.SplitSeq(front, "\n") {
		if value, ok := strings.CutPrefix(line, "description:"); ok {
			return strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}
	return ""
}

// heading returns a note's first heading.
func heading(note string) string {
	for line := range strings.SplitSeq(note, "\n") {
		if title, ok := strings.CutPrefix(line, "# "); ok {
			return title
		}
	}
	return ""
}

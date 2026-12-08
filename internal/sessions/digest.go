package sessions

import (
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Budget is how much a digest holds at most, in characters: about 50k
// tokens, so a review gets one in its prompt and has room left to work.
const Budget = 150_000

// Digest is the conversations one review reads at once.
type Digest struct {
	Text string
	// Count is how many sessions it holds, and Rest how many more there
	// are after them.
	Count, Rest int
	// End is when the last session it covers was used, the ones it leaves
	// out as job runs too: where the next review starts. It is zero when
	// there was nothing after the cutoff.
	End time.Time
}

// Collect gathers what the user wrote after cutoff, with the agent's
// replies, from the root sessions used since, the oldest first, until the
// text reaches budget characters; the first session goes in whatever its
// size. It leaves out the session self that asks, and a job's run unless
// the user wrote in it after the job's prompt: jobs names the sessions that
// are runs of jobs.
func Collect(sessionsDir string, cutoff time.Time, self string, jobs map[string]bool, budget int) (Digest, error) {
	var d Digest

	index, err := readIndex(filepath.Join(sessionsDir, "index.jsonl"))
	if err != nil {
		return d, err
	}

	var entries []indexEntry
	for id, e := range index {
		if (e.Role != "" && e.Role != "root") || id == self || e.Updated <= cutoff.UnixMilli() {
			continue
		}
		entries = append(entries, e)
	}
	sort.Slice(entries, func(a, b int) bool { return entries[a].Updated < entries[b].Updated })

	var text strings.Builder
	size := 0
	full := false
	for _, e := range entries {
		doc, users, err := render(filepath.Join(sessionsDir, e.ID, "log.jsonl"), e, cutoff.UnixMilli())
		if err != nil {
			continue
		}
		if doc == "" || (jobs[e.ID] && users < 2) {
			if !full {
				d.End = time.UnixMilli(e.Updated)
			}
			continue
		}

		// Blank lines go: a read of a file takes a limited number of lines.
		doc = dense(doc)
		n := utf8.RuneCountInString(doc)
		if full || d.Count > 0 && size+n > budget {
			full = true
			d.Rest++
			continue
		}

		text.WriteString(doc)
		size += n
		d.Count++
		d.End = time.UnixMilli(e.Updated)
	}
	d.Text = text.String()
	return d, nil
}

// dense drops the blank lines of a markdown text.
func dense(text string) string {
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			kept = append(kept, l)
		}
	}
	return strings.Join(kept, "\n") + "\n"
}

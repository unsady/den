package claude

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/unsady/den/internal/atomicfile"
	"github.com/unsady/den/internal/config"
)

// The bridge remembers the conversations claude can resume only while den
// runs. Close keeps them in a file for den's next start, so an update does
// not retell every conversation to a new process, which loses its thinking
// and the prompt cache.

// resumableFile is where Close keeps the conversations claude can resume.
func resumableFile(cfg config.Config) string {
	return filepath.Join(cfg.State, "claude", "resumable.json")
}

// saved is a closed session as the file keeps it.
type saved struct {
	Key      string   `json:"key"`
	ClaudeID string   `json:"claude_id"`
	Seen     []string `json:"seen"`
	Echo     string   `json:"echo"`
}

// Close ends the idle processes, as their idle time would, and keeps the
// conversations claude can resume for den's next start. A process that
// still answers or waits for tools ends with den, unkept.
func (c *Claude) Close() error {
	c.bridge.mu.Lock()
	for _, s := range c.bridge.sessions {
		s.mu.Lock()
		idle := !s.busy && len(s.emitted) == 0
		s.mu.Unlock()
		if idle {
			c.retire(s, "den stops")
		}
	}
	closed := slices.Clone(c.bridge.closed)
	c.bridge.mu.Unlock()

	kept := make([]saved, 0, len(closed))
	for _, cs := range closed {
		// The transcript is whole once its process has ended.
		select {
		case <-cs.exited:
		case <-time.After(10 * time.Second):
		}
		kept = append(kept, saved{Key: cs.key, ClaudeID: cs.claudeID, Seen: cs.seen, Echo: cs.echo})
	}
	if len(kept) == 0 {
		return nil
	}
	data, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	return atomicfile.Write(resumableFile(c.cfg), data, 0o600)
}

// Restore takes back the conversations the last Close kept. The file goes,
// so a den that stops without Close resumes none of them.
func (c *Claude) Restore() {
	kept := readResumable(c.cfg)
	if err := os.Remove(resumableFile(c.cfg)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("claude: %v", err)
	}
	ended := make(chan struct{})
	close(ended)

	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	for _, s := range kept {
		c.bridge.closed = append(c.bridge.closed, &closedSession{key: s.Key, claudeID: s.ClaudeID, seen: s.Seen, echo: s.Echo, why: "den restarted", exited: ended})
	}
	if n := len(c.bridge.closed) - maxClosed; n > 0 {
		c.bridge.closed = c.bridge.closed[n:]
	}
}

func readResumable(cfg config.Config) []saved {
	data, err := os.ReadFile(resumableFile(cfg))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var kept []saved
	if err == nil {
		err = json.Unmarshal(data, &kept)
	}
	if err != nil {
		log.Printf("claude: %s: %v", resumableFile(cfg), err)
		return nil
	}
	// A name that leaves the projects folder is not claude's.
	return slices.DeleteFunc(kept, func(s saved) bool {
		return s.ClaudeID == "" || strings.ContainsAny(s.ClaudeID, `/\.`)
	})
}

// Sweep removes every transcript claude kept but the ones of the
// conversations the last Close kept to resume.
func Sweep(cfg config.Config) error {
	projects := filepath.Join(ConfigDir(cfg), "projects")
	keep := map[string]bool{}
	for _, s := range readResumable(cfg) {
		keep[s.ClaudeID] = true
	}
	if len(keep) == 0 {
		return os.RemoveAll(projects)
	}

	dirs, err := os.ReadDir(projects)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, dir := range dirs {
		project := filepath.Join(projects, dir.Name())
		if !dir.IsDir() {
			errs = append(errs, os.RemoveAll(project))
			continue
		}
		entries, err := os.ReadDir(project)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, e := range entries {
			if !keep[strings.TrimSuffix(e.Name(), ".jsonl")] {
				errs = append(errs, os.RemoveAll(filepath.Join(project, e.Name())))
			}
		}
	}
	return errors.Join(errs...)
}

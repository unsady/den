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
	Conv     string   `json:"conv"`
	Model    string   `json:"model"`
	ClaudeID string   `json:"claude_id"`
	Seen     []string `json:"seen"`
	Echo     string   `json:"echo"`
}

// closeWait bounds how long Close waits for the requests that run and for
// the processes it ends.
const closeWait = 10 * time.Second

// Close ends the idle processes, as their idle time would, and keeps the
// conversations claude can resume for den's next start. It takes no new
// request, and waits for the ones that run. A process that waits for tools
// ends with den, unkept, and so does one that does not end in time: its
// transcript may not be whole.
func (c *Claude) Close() error {
	c.bridge.mu.Lock()
	c.bridge.closing = true
	c.bridge.mu.Unlock()
	deadline := time.After(closeWait)
	ran := make(chan struct{})
	go func() {
		c.bridge.active.Wait()
		close(ran)
	}()
	select {
	case <-ran:
	case <-deadline:
	}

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

	var kept []saved
	for _, cs := range closed {
		select {
		case <-cs.exited:
		case <-deadline:
			continue
		}
		kept = append(kept, saved{Conv: cs.conv, Model: cs.model, ClaudeID: cs.claudeID, Seen: cs.seen, Echo: cs.echo})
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

// Restore takes back the conversations the last Close kept whose
// transcripts are there. The file goes, so a den that stops without Close
// resumes none of them.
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
		if !c.hasTranscript(s.ClaudeID) {
			continue
		}
		c.bridge.closed = append(c.bridge.closed, &closedSession{conv: s.Conv, model: s.Model, claudeID: s.ClaudeID, seen: s.Seen, echo: s.Echo, why: "den restarted", exited: ended})
	}
	if n := len(c.bridge.closed) - maxClosed; n > 0 {
		for _, cs := range c.bridge.closed[:n] {
			c.forget(cs.claudeID)
		}
		c.bridge.closed = c.bridge.closed[n:]
	}
}

// ForgetSession drops the conversations of den's session id, a live process
// included, and their transcripts, which hold what the user said.
func (c *Claude) ForgetSession(id string) {
	prefix := id + "/"
	c.bridge.mu.Lock()
	var live []*session
	for _, s := range c.bridge.sessions {
		if strings.HasPrefix(s.conv, prefix) {
			live = append(live, s)
		}
	}
	c.bridge.closed = slices.DeleteFunc(c.bridge.closed, func(cs *closedSession) bool {
		if strings.HasPrefix(cs.conv, prefix) {
			c.forget(cs.claudeID)
			return true
		}
		return false
	})
	c.bridge.mu.Unlock()

	for _, s := range live {
		s.stop()
		c.drop(s)
		go func() {
			<-s.exited
			s.mu.Lock()
			id := s.claudeID
			s.mu.Unlock()
			c.forget(id)
		}()
	}
}

// hasTranscript says whether claude kept the transcript of claudeID.
func (c *Claude) hasTranscript(claudeID string) bool {
	files, _ := filepath.Glob(filepath.Join(ConfigDir(c.cfg), "projects", "*", claudeID+".jsonl"))
	return len(files) > 0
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
		return s.ClaudeID == "" || strings.ContainsAny(s.ClaudeID, `/\.*?[`)
	})
}

// Sweep removes every transcript claude kept but the ones of the
// conversations the last Close kept to resume, while Claude is connected.
func Sweep(cfg config.Config) error {
	projects := filepath.Join(ConfigDir(cfg), "projects")
	keep := map[string]bool{}
	if New(cfg).Connected() {
		for _, s := range readResumable(cfg) {
			keep[s.ClaudeID] = true
		}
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

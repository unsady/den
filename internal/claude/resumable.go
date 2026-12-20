package claude

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

// The bridge keeps what it knows of each conversation in a file of its own,
// written after every turn, so that claude resumes it from its transcript
// after den restarts, however den stopped. A conversation and its
// transcript go only with its den session.

// conversationsDir holds a file for each conversation claude can resume.
func conversationsDir(cfg config.Config) string {
	return filepath.Join(cfg.State, "claude", "conversations")
}

// conversationFile is where the bridge keeps conv.
func conversationFile(cfg config.Config, conv string) string {
	sum := sha256.Sum256([]byte(conv))
	return filepath.Join(conversationsDir(cfg), hex.EncodeToString(sum[:16])+".json")
}

// saved is a conversation as its file keeps it.
type saved struct {
	Conv        string   `json:"conv"`
	Owner       string   `json:"owner"`
	Model       string   `json:"model"`
	ClaudeID    string   `json:"claude_id"`
	Seen        []string `json:"seen"`
	Echo        string   `json:"echo"`
	Interrupted bool     `json:"interrupted,omitempty"`
	Stopped     []string `json:"stopped,omitempty"`
	Compact     bool     `json:"compact,omitempty"`
}

// valid says whether the file's claude name stays in claude's projects.
func (s saved) valid() bool {
	return s.Conv != "" && s.ClaudeID != "" && !strings.ContainsAny(s.ClaudeID, `/\.*?[`)
}

// save writes what the bridge knows of s's conversation.
func (c *Claude) save(s *session) {
	if s.conv == "" {
		return
	}
	s.mu.Lock()
	if s.forgotten {
		s.mu.Unlock()
		return
	}
	kept := saved{Conv: s.conv, Owner: s.owner, Model: s.model, ClaudeID: s.claudeID, Seen: s.seen, Echo: s.echo, Compact: s.compact}
	s.mu.Unlock()
	c.write(kept)
}

// keep writes what the bridge knows of a closed conversation.
func (c *Claude) keep(cs *closedSession) {
	c.write(saved{Conv: cs.conv, Owner: cs.owner, Model: cs.model, ClaudeID: cs.claudeID, Seen: cs.seen, Echo: cs.echo, Interrupted: cs.interrupted, Stopped: cs.stopped, Compact: cs.compact})
}

func (c *Claude) write(kept saved) {
	if !kept.valid() {
		return
	}
	data, err := json.Marshal(kept)
	if err == nil {
		err = os.MkdirAll(conversationsDir(c.cfg), 0o700)
	}
	if err == nil {
		err = atomicfile.Write(conversationFile(c.cfg, kept.Conv), data, 0o600)
	}
	if err != nil {
		log.Printf("claude: keeping conversation %s: %v", kept.Conv, err)
	}
}

// closeWait bounds how long Close waits for the requests that run and for
// the processes it ends.
const closeWait = 10 * time.Second

// Close ends the idle processes, as their idle time would. It takes no new
// request, and waits for the ones that run. A process that waits for tools
// ends with den: its conversation keeps what claude had at its last turn.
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

	for _, cs := range closed {
		select {
		case <-cs.exited:
		case <-deadline:
			return errors.New("claude processes did not end in time: their transcripts may lack the last turn")
		}
	}
	return nil
}

// Restore takes back the conversations the bridge kept. One whose
// transcript is gone cannot resume: the log says so, and its next request
// fails.
func (c *Claude) Restore() {
	kept, err := readConversations(c.cfg)
	if err != nil {
		log.Printf("claude: %v", err)
	}
	legacy := readLegacy(c.cfg)

	ended := make(chan struct{})
	close(ended)

	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	for _, s := range kept {
		if !c.hasTranscript(s.ClaudeID) {
			log.Printf("claude: the transcript of conversation %s is gone", s.Conv)
			continue
		}
		c.bridge.closed = append(c.bridge.closed, &closedSession{conv: s.Conv, owner: s.Owner, model: s.Model, claudeID: s.ClaudeID, seen: s.Seen, echo: s.Echo, interrupted: s.Interrupted, stopped: s.Stopped, compact: s.Compact, why: "den restarted", exited: ended})
	}
	for _, s := range legacy {
		if c.hasTranscript(s.ClaudeID) {
			c.bridge.legacy = append(c.bridge.legacy, &closedSession{conv: s.Conv, model: s.Model, claudeID: s.ClaudeID, seen: s.Seen, echo: s.Echo, why: "den restarted", exited: ended})
		}
	}
}

// hasTranscript says whether claude kept the transcript of claudeID.
func (c *Claude) hasTranscript(claudeID string) bool {
	files, _ := filepath.Glob(filepath.Join(ConfigDir(c.cfg), "projects", "*", claudeID+".jsonl"))
	return len(files) > 0
}

// readConversations reads the conversations the bridge kept.
func readConversations(cfg config.Config) ([]saved, error) {
	entries, err := os.ReadDir(conversationsDir(cfg))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var kept []saved
	var errs []error
	for _, e := range entries {
		path := filepath.Join(conversationsDir(cfg), e.Name())
		data, err := os.ReadFile(path)
		var s saved
		if err == nil {
			err = json.Unmarshal(data, &s)
		}
		if err == nil && !s.valid() {
			err = errors.New("it names no conversation claude can resume")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
			continue
		}
		kept = append(kept, s)
	}
	return kept, errors.Join(errs...)
}

// legacyFile is where an older den kept the conversations claude could
// resume, named by den's session and the hash of their opening messages.
// Restore reads it until each is resumed or its session goes: drop it, and
// bridge.legacy, once dens older than v0.21 are gone.
func legacyFile(cfg config.Config) string {
	return filepath.Join(cfg.State, "claude", "resumable.json")
}

func readLegacy(cfg config.Config) []saved {
	data, err := os.ReadFile(legacyFile(cfg))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var kept []saved
	if err == nil {
		err = json.Unmarshal(data, &kept)
	}
	if err != nil {
		log.Printf("claude: %s: %v", legacyFile(cfg), err)
		return nil
	}
	return slices.DeleteFunc(kept, func(s saved) bool { return !s.valid() })
}

// adopt takes the older den's conversation of den session owner that conv
// continues: the one whose messages begin the request's.
func (c *Claude) adopt(msgs []message, fps []string, conv, owner string) {
	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	for i, cs := range c.bridge.legacy {
		if !strings.HasPrefix(cs.conv, owner+"/") {
			continue
		}
		if _, reason := turnTail(msgs, fps, cs.seen, cs.echo, cs.interrupted, cs.stopped); reason != "" {
			continue
		}
		c.bridge.legacy = slices.Delete(c.bridge.legacy, i, i+1)
		cs.conv, cs.owner = conv, owner
		c.bridge.closed = append(c.bridge.closed, cs)
		c.keep(cs)
		if len(c.bridge.legacy) == 0 {
			os.Remove(legacyFile(c.cfg))
		}
		log.Printf("claude: took conversation %s from an older den", conv)
		return
	}
}

// ForgetSession drops the conversations of den's session id, its own and
// its subagents', a live process included, and their transcripts, which
// hold what the user said.
func (c *Claude) ForgetSession(id string) {
	c.bridge.mu.Lock()
	var live []*session
	for _, s := range c.bridge.sessions {
		if s.owner == id {
			s.mu.Lock()
			s.forgotten = true
			s.mu.Unlock()
			live = append(live, s)
		}
	}
	var gone []string
	c.bridge.closed = slices.DeleteFunc(c.bridge.closed, func(cs *closedSession) bool {
		if cs.owner == id {
			gone = append(gone, cs.conv)
			c.forget(cs.claudeID)
			return true
		}
		return false
	})
	c.bridge.legacy = slices.DeleteFunc(c.bridge.legacy, func(cs *closedSession) bool {
		if strings.HasPrefix(cs.conv, id+"/") {
			c.forget(cs.claudeID)
			return true
		}
		return false
	})
	c.bridge.mu.Unlock()

	for _, conv := range gone {
		c.unkeep(conv)
	}
	for _, s := range live {
		s.stop()
		c.drop(s)
		c.unkeep(s.conv)
		go func() {
			<-s.exited
			s.mu.Lock()
			id := s.claudeID
			s.mu.Unlock()
			c.forget(id)
		}()
	}
}

// unkeep removes the file of conv.
func (c *Claude) unkeep(conv string) {
	if err := os.Remove(conversationFile(c.cfg, conv)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("claude: %v", err)
	}
}

// Sweep removes the transcripts claude kept that no conversation the
// bridge kept names; without Claude, all of them and the conversations.
func Sweep(cfg config.Config) error {
	projects := filepath.Join(ConfigDir(cfg), "projects")
	if !New(cfg).Connected() {
		return errors.Join(os.RemoveAll(projects), os.RemoveAll(conversationsDir(cfg)), os.RemoveAll(legacyFile(cfg)))
	}
	kept, err := readConversations(cfg)
	if err != nil {
		// A file it cannot read may name a transcript.
		return err
	}
	keep := map[string]bool{}
	for _, s := range append(kept, readLegacy(cfg)...) {
		keep[s.ClaudeID] = true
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

package claude

import (
	"errors"
	"fmt"
	"log"
)

// ErrNoConversation is Compact's error for a session Claude has no
// conversation of.
var ErrNoConversation = errors.New("Claude has no conversation for this session yet")

// Compact has claude compact the conversation of den session id, as its own
// /compact does: at once when its process is idle, else before its next
// turn, which scheduled says. claude keeps the summary in its transcript;
// fx keeps the whole session.
func (c *Claude) Compact(id string) (scheduled bool, err error) {
	c.bridge.mu.Lock()
	var live *session
	for _, s := range c.bridge.sessions {
		if s.conv == id {
			live = s
			break
		}
	}
	if live == nil {
		defer c.bridge.mu.Unlock()
		for _, cs := range c.bridge.closed {
			if cs.conv == id {
				cs.compact = true
				c.keep(cs)
				return true, nil
			}
		}
		return false, ErrNoConversation
	}
	// Held busy under the bridge's lock, the session cannot close meanwhile.
	live.mu.Lock()
	if live.busy || len(live.emitted) > 0 {
		live.compact = true
		live.mu.Unlock()
		c.bridge.mu.Unlock()
		c.save(live)
		return true, nil
	}
	live.busy, live.compact = true, true
	if live.timer != nil {
		live.timer.Stop()
	}
	live.mu.Unlock()
	c.bridge.mu.Unlock()

	err = c.compactDue(live)
	live.mu.Lock()
	live.free()
	live.mu.Unlock()
	c.save(live)
	c.rest(live)
	return false, err
}

// compactDue has claude compact s's conversation when it is due, between
// turns, and waits for it. The caller holds s busy.
func (c *Claude) compactDue(s *session) error {
	s.mu.Lock()
	due := s.compact
	s.mu.Unlock()
	if !due {
		return nil
	}

	// Asked once: a compaction that fails is not tried again.
	s.mu.Lock()
	s.compact = false
	s.mu.Unlock()
	defer c.save(s)

	log.Printf("claude: compacting the conversation of %s", s.conv)
	if err := s.send(userTurn(turn{text: "/compact"})); err != nil {
		return fmt.Errorf("claude stopped: %s", s.exit)
	}
	for ev := range s.events {
		if ev.Type != "result" {
			continue
		}
		if ev.IsError {
			return errors.New(clip(ev.Result))
		}
		return nil
	}
	return fmt.Errorf("claude stopped: %s", s.exit)
}

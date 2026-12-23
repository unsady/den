package claude

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"
)

// ErrNoConversation is Compact's error for a session Claude has no
// conversation of.
var ErrNoConversation = errors.New("Claude has no conversation for this session yet")

// errWorking is Compact's error while claude answers in the session.
var errWorking = errors.New("Claude still works in this session")

// Compact has claude compact the conversation of den session id, as its own
// /compact does: in its idle process, or in one that resumes it for that
// alone. claude keeps the summary in its transcript; fx keeps the whole
// session. When ctx ends, claude is told to give it up and its process closes.
func (c *Claude) Compact(ctx context.Context, id string) error {
	c.bridge.mu.Lock()
	if c.bridge.closing {
		c.bridge.mu.Unlock()
		return errors.New("den is stopping")
	}
	c.bridge.active.Add(1)
	c.bridge.mu.Unlock()
	defer c.bridge.active.Done()

	// A stopped turn may have left a process that waits for results that
	// will not come.
	c.interruptHeld(id)

	s, err := c.claimIdle(id)
	if err != nil {
		return err
	}
	if s != nil {
		err := c.compact(ctx, s)
		if ctx.Err() != nil {
			c.bridge.mu.Lock()
			c.retire(s, "stopped compacting")
			c.bridge.mu.Unlock()
			return err
		}

		s.mu.Lock()
		s.free()
		s.mu.Unlock()
		c.save(s)
		c.rest(s)
		return err
	}

	s, err = c.wake(ctx, id)
	if err != nil {
		return err
	}
	err = c.compact(ctx, s)
	// The next turn needs a process with its own tools and system prompt.
	c.bridge.mu.Lock()
	c.retire(s, "compacted")
	c.bridge.mu.Unlock()
	return err
}

// claimIdle holds the live process of conv busy, or returns nil when it has
// none.
func (c *Claude) claimIdle(conv string) (*session, error) {
	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	for _, s := range c.bridge.sessions {
		if s.conv != conv {
			continue
		}
		// Held busy under the bridge's lock, the session cannot close
		// meanwhile.
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.busy {
			return nil, errWorking
		}
		s.busy = true
		if s.timer != nil {
			s.timer.Stop()
		}
		return s, nil
	}
	return nil, nil
}

// wake starts a process that resumes the closed conversation conv, without
// tools or a system prompt, which compacting does not need.
func (c *Claude) wake(ctx context.Context, conv string) (*session, error) {
	if !c.knows(conv) {
		return nil, ErrNoConversation
	}
	token, err := c.Token()
	if err != nil {
		return nil, err
	}
	if c.bin == "" {
		if err := c.Install(ctx); err != nil {
			return nil, err
		}
	}

	c.bridge.mu.Lock()
	i := slices.IndexFunc(c.bridge.closed, func(cs *closedSession) bool { return cs.conv == conv })
	if i < 0 {
		c.bridge.mu.Unlock()
		return nil, ErrNoConversation
	}
	cs := c.bridge.closed[i]
	c.bridge.closed = slices.Delete(c.bridge.closed, i, i+1)
	c.bridge.mu.Unlock()
	putBack := func() {
		c.bridge.mu.Lock()
		c.bridge.closed = append(c.bridge.closed, cs)
		c.bridge.mu.Unlock()
	}

	// Two processes must not write the same transcript.
	select {
	case <-cs.exited:
	case <-time.After(10 * time.Second):
	case <-ctx.Done():
		putBack()
		return nil, ctx.Err()
	}
	s, err := c.start(token, request{Model: cs.model}, "", conv, cs.owner, "", cs.claudeID)
	if err != nil {
		putBack()
		return nil, err
	}

	s.mu.Lock()
	s.seen, s.echo, s.interrupted, s.stopped = cs.seen, cs.echo, cs.interrupted, cs.stopped
	// A process that ends on its own leaves the conversation as it was.
	s.before, s.beforeEcho, s.userTurn = cs.seen, cs.echo, true
	s.mu.Unlock()
	return s, nil
}

// compact has claude compact s's conversation and waits for it, until
// ctx ends. The caller holds s busy.
func (c *Claude) compact(ctx context.Context, s *session) error {
	log.Printf("claude: compacting the conversation of %s", s.conv)
	if err := s.send(userTurn(turn{text: "/compact"})); err != nil {
		return fmt.Errorf("claude stopped: %s", s.exit)
	}
	for {
		select {
		case <-ctx.Done():
			s.interrupt()
			return ctx.Err()
		case ev, ok := <-s.events:
			switch {
			case !ok:
				return fmt.Errorf("claude stopped: %s", s.exit)
			case ev.Type != "result":
			case ev.IsError:
				return errors.New(clip(ev.Result))
			default:
				return nil
			}
		}
	}
}

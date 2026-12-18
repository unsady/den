package chat

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/unsady/den/internal/notify"
	"github.com/unsady/den/internal/runner"
)

// What the chat shows while a turn runs: typing, and the latest steps.

func (c *Chat) showTyping(ctx context.Context, done <-chan struct{}) {
	t := time.NewTicker(typing)
	defer t.Stop()

	for {
		if telegram, err := notify.Load(c.cfg); err == nil {
			call, cancel := context.WithTimeout(ctx, typing)
			_ = telegram.Typing(call)
			cancel()
		}
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-t.C:
		}
	}
}

// Note shows text under the running step of the progress message of the
// chat agent's turn in session, until the next step. It drops the text when
// the chat's agent runs no turn there, such as for a job's agent, or an
// earlier note waits.
func (c *Chat) Note(session, text string) {
	c.mu.Lock()
	running := session != "" && c.steering[session] == c.agent
	c.mu.Unlock()
	if !running {
		return
	}
	select {
	case c.notes <- clipRunes(strings.TrimSpace(text), 200):
	default:
	}
}

// progress is what a turn reports as it goes: a line fx wrote for a step,
// or what the agent said before the step.
type progress struct {
	step runner.Step
	said string
}

// showProgress keeps one message in the chat that lists the latest steps fx
// reported, and deletes it when done closes, before the reply is sent.
// Without show, as for a turn the app asked for, it only reads the steps.
func (c *Chat) showProgress(ctx context.Context, lines <-chan progress, done <-chan struct{}, show bool) {
	t := time.NewTicker(progressEvery)
	defer t.Stop()

	var (
		recent  []stepGroup
		skipped int
		id      int64
		changed bool
		note    string
	)
	// A note left from a turn that ended belongs to no step of this one.
	select {
	case <-c.notes:
	default:
	}
	for {
		select {
		case note = <-c.notes:
			changed = len(recent) > 0

		case p := <-lines:
			// What the agent said goes under the step it came with, as a
			// note does.
			if p.said != "" {
				note = clipRunes(p.said, 200)
				changed = len(recent) > 0
				continue
			}
			text, ok := label(p.step)
			if !ok {
				continue
			}
			note = ""
			// The same step again counts up instead of adding a line.
			if n := len(recent); n > 0 && recent[n-1].text == text {
				recent[n-1].count++
			} else {
				recent = append(recent, stepGroup{text: text, count: 1})
			}
			if len(recent) > steps {
				skipped += recent[0].count
				recent = recent[1:]
			}
			changed = true

		case <-t.C:
			if !changed || !show {
				continue
			}
			telegram, err := notify.Load(c.cfg)
			if err != nil {
				continue
			}
			text := progressText(recent, skipped)
			if note != "" {
				text += "\n   " + note
			}
			call, cancel := context.WithTimeout(ctx, typing)
			if id == 0 {
				id, err = telegram.Post(call, text)
			} else {
				err = telegram.Edit(call, id, text)
			}
			cancel()
			if err != nil {
				log.Printf("chat: progress: %v", err)
			}
			changed = false

		case <-done:
			if id == 0 {
				return
			}
			if telegram, err := notify.Load(c.cfg); err == nil {
				call, cancel := context.WithTimeout(ctx, typing)
				if err := telegram.Delete(call, id); err != nil {
					log.Printf("chat: progress: %v", err)
				}
				cancel()
			}
			return
		}
	}
}

func progressText(recent []stepGroup, skipped int) string {
	text := "Working…"
	if skipped > 0 {
		if skipped == 1 {
			text += " (1 earlier step)"
		} else {
			text += fmt.Sprintf(" (%d earlier steps)", skipped)
		}
	}
	// Every step but the last is over; the last runs now.
	for i, g := range recent {
		if i < len(recent)-1 {
			text += "\n• " + g.done().String()
		} else {
			text += "\n→ " + g.String() + "…"
		}
	}
	return text
}

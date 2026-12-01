// Package today keeps the user's day for the app's Today view: the to-dos
// the agent writes in the space's today.md, some at a time of the day,
// which the user ticks off in the app. The agent clears the list itself.
package today

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/proc"
)

// File is the to-do list in the space.
const File = "today.md"

// ErrChanged says the to-do the app ticked is no longer where it was: the
// agent changed the list since the app read it.
var ErrChanged = errors.New("the list changed since it was read")

// Task is a to-do of the list.
type Task struct {
	// Time is when in the day it is, such as 15:00 or 15:00–16:00, for an
	// item that starts with one.
	Time string `json:"time,omitempty"`
	Text string `json:"text"`
	Done bool   `json:"done"`
}

// task matches a to-do line: a list item that starts with a checkbox.
var task = regexp.MustCompile(`^(\s*[-*+]\s+\[)([ xX])(\]\s+)(.*)$`)

// clock matches the time an item starts with, such as 15:00 or 9:30, or
// the span, such as 15:00–16:00.
var clock = regexp.MustCompile(`^([01]?\d|2[0-3]):([0-5]\d)((?:\s*[-–]\s*\d{1,2}:\d{2})?)[\s,]+(\S.*)$`)

// parse is the to-do of an item's text after its checkbox.
func parse(text string, done bool) Task {
	text = strings.TrimSpace(text)
	if m := clock.FindStringSubmatch(text); m != nil {
		hour := m[1]
		if len(hour) == 1 {
			hour = "0" + hour
		}
		at := hour + ":" + m[2]
		if end := strings.TrimLeft(m[3], "-– \t"); end != "" {
			at += "–" + end
		}
		return Task{Time: at, Text: m[4], Done: done}
	}
	return Task{Text: text, Done: done}
}

// Tasks reads the to-do list. A missing file has none.
func Tasks(cfg config.Config) ([]Task, error) {
	data, err := read(cfg)
	if err != nil {
		return nil, err
	}

	tasks := []Task{}
	for _, line := range strings.Split(string(data), "\n") {
		if m := task.FindStringSubmatch(line); m != nil && strings.TrimSpace(m[4]) != "" {
			tasks = append(tasks, parse(m[4], m[2] != " "))
		}
	}
	return tasks, nil
}

// writing holds one Check at a time.
var writing sync.Mutex

// Check ticks the to-do at index, or with done false unticks it, when that
// to-do still reads text, its time aside. The agent's next commit takes the
// tick. A tick names its to-do rather than the list's version, so ticks that
// overlap, from one device or two, all land.
func Check(cfg config.Config, index int, text string, done bool) error {
	writing.Lock()
	defer writing.Unlock()

	data, err := read(cfg)
	if err != nil {
		return err
	}

	all := strings.Split(string(data), "\n")
	n, at := 0, -1
	for i, line := range all {
		m := task.FindStringSubmatch(line)
		if m == nil || strings.TrimSpace(m[4]) == "" {
			continue
		}
		if n == index {
			if parse(m[4], false).Text != text {
				return ErrChanged
			}
			at = i
			mark := " "
			if done {
				mark = "x"
			}
			all[i] = m[1] + mark + m[3] + m[4]
			break
		}
		n++
	}
	if at < 0 {
		return ErrChanged
	}

	changed := strings.Join(all, "\n")
	if changed == string(data) {
		return nil
	}
	// The agent may have written the list since it was read: its change
	// stays, and the tick is refused. What is left is the moment between
	// this read and the write.
	if now, err := read(cfg); err != nil {
		return err
	} else if string(now) != string(data) {
		return ErrChanged
	}
	return proc.WriteFile(cfg, filepath.Join(cfg.Space, File), []byte(changed), 0o644)
}

func read(cfg config.Config) ([]byte, error) {
	path := filepath.Join(cfg.Space, File)
	// cat fails the same way for a missing file and any other error, so
	// den asks first, which it may do as root.
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return proc.ReadFile(cfg, path)
}

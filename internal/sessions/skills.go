package sessions

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// skillPath finds the agent's own skills that a tool call names.
var skillPath = regexp.MustCompile(`\.fx/skills/([A-Za-z0-9._-]+)/`)

// SkillsUsed tells, for each of the agent's own skills, when a session last
// opened or changed it: the last tool call that named a file in it.
func SkillsUsed(sessionsDir string) (map[string]time.Time, error) {
	logs, err := filepath.Glob(filepath.Join(sessionsDir, "*", "log.jsonl"))
	if err != nil {
		return nil, err
	}

	used := map[string]time.Time{}
	for _, path := range logs {
		if err := skillsIn(path, used); err != nil {
			return nil, err
		}
	}
	return used, nil
}

func skillsIn(path string, used map[string]time.Time) error {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()

	// A line can hold a whole file the agent wrote, so it is read without
	// a limit.
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 && bytes.Contains(line, []byte(`"tool_call"`)) && bytes.Contains(line, []byte(".fx/skills/")) {
			note(line, used)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func note(line []byte, used map[string]time.Time) {
	var e event
	if json.Unmarshal(line, &e) != nil || e.Type != "tool_call" {
		return
	}

	var d struct {
		Args string `json:"arguments_json"`
	}
	if json.Unmarshal(e.Data, &d) != nil {
		return
	}

	at := time.UnixMilli(e.TS)
	for _, m := range skillPath.FindAllStringSubmatch(d.Args, -1) {
		if at.After(used[m[1]]) {
			used[m[1]] = at
		}
	}
}

package sessions

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"time"
)

// skillPath finds the agent's own skills that a tool call names by path.
var skillPath = regexp.MustCompile(`\.fx/skills/([A-Za-z0-9._-]+)`)

// SkillsUsed tells, for each skill, when a session last opened or changed
// it: the last tool call that opened it with the skill tool or named a file
// in the agent's own skills. It leaves out the sessions in skip, such as
// den's own upkeep, which reads skills without using them.
func SkillsUsed(sessionsDir string, skip map[string]bool) (map[string]time.Time, error) {
	logs, err := filepath.Glob(filepath.Join(sessionsDir, "*", "log.jsonl"))
	if err != nil {
		return nil, err
	}

	used := map[string]time.Time{}
	for _, log := range logs {
		if skip[filepath.Base(filepath.Dir(log))] {
			continue
		}
		if err := skillsIn(log, used); err != nil {
			return nil, err
		}
	}
	return used, nil
}

func skillsIn(log string, used map[string]time.Time) error {
	f, err := os.Open(log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()

	// A line can hold a whole file the agent wrote, so it is read without
	// a limit. The last line may have no newline: it comes with io.EOF.
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return err
		}

		if bytes.Contains(line, []byte(`"tool_call"`)) {
			note(line, used)
		}

		if err == io.EOF {
			return nil
		}
	}
}

func note(line []byte, used map[string]time.Time) {
	var e event
	if json.Unmarshal(line, &e) != nil || e.Type != "tool_call" {
		return
	}

	var d struct {
		Tool string `json:"tool_name"`
		Args string `json:"arguments_json"`
	}
	if json.Unmarshal(e.Data, &d) != nil {
		return
	}

	var names []string
	if d.Tool == "skill" {
		// The skill tool takes a location such as skill:<hash>:0/<name>.
		var args struct {
			Location string `json:"location"`
		}
		if json.Unmarshal([]byte(d.Args), &args) == nil && args.Location != "" {
			names = append(names, path.Base(args.Location))
		}
	}
	for _, m := range skillPath.FindAllStringSubmatch(d.Args, -1) {
		names = append(names, m[1])
	}

	at := time.UnixMilli(e.TS)
	for _, name := range names {
		if at.After(used[name]) {
			used[name] = at
		}
	}
}

package sessions

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSkillsUsed(t *testing.T) {
	dir := t.TempDir()

	write(t, filepath.Join(dir, "a", "log.jsonl"), `{"kind":"item","type":"tool_call","ts":1000,"data":{"tool_name":"read_file","arguments_json":"{\"path\":\"/home/agent/space/.fx/skills/trip-planning/SKILL.md\"}"}}
{"kind":"item","type":"tool_result","ts":9000,"data":{"text":".fx/skills/trip-planning/SKILL.md"}}
{"kind":"item","type":"tool_call","ts":2000,"data":{"tool_name":"shell","arguments_json":"{\"command\":\"wc -w .fx/skills/*/SKILL.md\"}"}}
`)
	// A write of a whole file is one long line.
	long := strings.Repeat("x", 200_000)
	write(t, filepath.Join(dir, "b", "log.jsonl"), `{"kind":"item","type":"tool_call","ts":3000,"data":{"tool_name":"write_file","arguments_json":"{\"path\":\".fx/skills/trip-planning/SKILL.md\",\"content\":\"`+long+`\"}"}}
{"kind":"item","type":"tool_call","ts":500,"data":{"tool_name":"read_file","arguments_json":"{\"path\":\".fx/skills/lamp-shopping/SKILL.md\"}"}}
{"kind":"item","type":"tool_call","ts":4000,"data":{"tool_name":"read_file","arguments_json":"{\"path\":\"/home/agent/.agents/skills/web/SKILL.md\"}"}}
{"kind":"item","type":"tool_call","ts":5000,"data":{"tool_name":"skill","arguments_json":"{\"location\": \"skill:e070abc5ce751f0a:0/news\"}"}}
{"kind":"item","type":"tool_call","ts":6000,"data":{"tool_name":"shell","arguments_json":"{\"command\":\"git mv .fx/skills-archive/garden .fx/skills/garden\"}"}}`)
	// den's upkeep reads skills without using them.
	write(t, filepath.Join(dir, "tidy", "log.jsonl"), `{"kind":"item","type":"tool_call","ts":7000,"data":{"tool_name":"read_file","arguments_json":"{\"path\":\".fx/skills/lamp-shopping/SKILL.md\"}"}}`)

	used, err := SkillsUsed(dir, map[string]bool{"tidy": true})
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]time.Time{
		"trip-planning": time.UnixMilli(3000),
		"lamp-shopping": time.UnixMilli(500),
		"news":          time.UnixMilli(5000),
		"garden":        time.UnixMilli(6000),
	}
	if len(used) != len(want) {
		t.Fatalf("want %v, got %v", want, used)
	}
	for name, at := range want {
		if !used[name].Equal(at) {
			t.Errorf("%s: want %v, got %v", name, at, used[name])
		}
	}
}

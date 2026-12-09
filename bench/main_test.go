package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestGrade(t *testing.T) {
	c := Case{Expect: []string{"QX7RLM", "whisky|whiskey"}, Reject: []string{"62,000"}}

	missing, found := grade(c, "Code qx7rlm; get her a Japanese WHISKEY.")
	if len(missing) > 0 || len(found) > 0 {
		t.Errorf("a full reply: missing %v, found %v", missing, found)
	}

	missing, found = grade(c, "Next one at 62,000.")
	if !slices.Equal(missing, c.Expect) || !slices.Equal(found, c.Reject) {
		t.Errorf("a wrong reply: missing %v, found %v", missing, found)
	}
}

func TestEveningZone(t *testing.T) {
	for hour := range 24 {
		now := time.Date(2026, 12, 9, hour, 30, 0, 0, time.UTC)
		loc, err := time.LoadLocation(eveningZone(now))
		if err != nil {
			t.Fatal(err)
		}
		if h := now.In(loc).Hour(); h != 19 {
			t.Errorf("at %02d UTC %s reads %d", hour, eveningZone(now), h)
		}
	}
}

func TestScenarios(t *testing.T) {
	paths, _ := filepath.Glob("scenarios/*.json")
	if len(paths) == 0 {
		t.Fatal("no scenarios")
	}
	for _, p := range paths {
		sc, err := loadScenario(p)
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(filepath.Join("fixtures", sc.Fixture, "space")); sc.Fixture == "" || err != nil || !info.IsDir() {
			t.Errorf("%s: no fixture %q", p, sc.Fixture)
		}
		for _, c := range sc.Cases {
			if c.Name == "" || c.Ask == "" || len(c.Expect) == 0 {
				t.Errorf("%s: case %+v needs a name, an ask, and words to expect", p, c)
			}
		}
	}
}

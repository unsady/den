package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/unsady/den/internal/jobs"
)

func TestSkillUses(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()

	for name, changed := range map[string]time.Time{
		"trip-planning": now.Add(-60 * 24 * time.Hour),
		"lamp-shopping": now.Add(-40 * 24 * time.Hour),
		"news":          now.Add(-90 * 24 * time.Hour),
		"fresh":         now.Add(-time.Hour),
	} {
		file := filepath.Join(dir, name, "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("---\nname: "+name+"\n---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, changed, changed); err != nil {
			t.Fatal(err)
		}
	}

	used := map[string]time.Time{"trip-planning": now.Add(-5 * 24 * time.Hour)}
	list := []jobs.Job{
		{Name: "news-daily", Prompt: "Use the news skill in daily mode."},
		{Name: "other", Prompt: "Use the news-digest skill."},
	}

	uses, err := skillUses(dir, used, list, now)
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]skillUse{}
	var order []string
	for _, u := range uses {
		got[u.Name] = u
		order = append(order, u.Name)
	}
	if !slices.Equal(order, []string{"news", "lamp-shopping", "trip-planning", "fresh"}) {
		t.Errorf("want the longest unused first, got %v", order)
	}
	if got["trip-planning"].Days != 5 || got["lamp-shopping"].Days != 40 || got["fresh"].Days != 0 {
		t.Errorf("wrong days: %+v", uses)
	}
	if !slices.Equal(got["news"].Jobs, []string{"news-daily"}) || got["lamp-shopping"].Jobs != nil {
		t.Errorf("wrong jobs: %+v", uses)
	}
}

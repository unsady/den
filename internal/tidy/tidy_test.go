package tidy

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/jobs"
	"github.com/unsady/den/internal/seed"
	"github.com/unsady/den/internal/skills"
)

func TestFindingsLeaveWhatIsCloseToTheRules(t *testing.T) {
	s := Space{
		Skills: []Skill{
			{Use: skills.Use{Name: "a-little-long", Days: 2}, Words: skillMax},
			{Use: skills.Use{Name: "old-but-named", Days: 90, Jobs: []string{"news-daily"}}, Words: 300},
		},
		Notes:    []seed.Note{{Path: "notes/trips.md", Description: strings.Repeat("word ", describeMax)}},
		Sections: []Section{{Name: "User", Words: 250, Limit: 250}},
		Jobs:     []jobs.Job{{Name: "news-daily", Prompt: "Use the news skill. Send nothing when there is no news."}},
	}
	if found := Findings(s); len(found) != 0 {
		t.Errorf("want nothing to do, got %q", found)
	}
}

func TestFindings(t *testing.T) {
	s := Space{
		Skills: []Skill{
			{Use: skills.Use{Name: "trip-planning", Days: 1}, Words: skillMax + 1, Quiet: true},
			{Use: skills.Use{Name: "lamp-shopping", Days: unusedDays + 1}, Words: 2000},
		},
		Notes: []seed.Note{
			{Path: "notes/bare.md", Heading: "Bare"},
			{Path: "notes/long.md", Description: strings.Repeat("word ", describeMax+1)},
		},
		Sections: []Section{{Name: "Soul", Words: 131, Limit: 130}},
		Jobs:     []jobs.Job{{Name: "mail-check", Prompt: "Reply SILENT when there is no mail."}},
		Changed:  []string{"a1b2c3d", "e4f5a6b"},
		Added:    []string{"notes/garden.md"},
	}
	found := strings.Join(Findings(s), "\n")
	for _, want := range []string{
		"Soul section of AGENTS.md has 131 words, over its 130: merge or delete stale lines down to about 110.",
		"`git show a1b2c3d e4f5a6b -- AGENTS.md`",
		"Skill trip-planning has 901 words: rewrite it to under 700.",
		"Skill trip-planning names den's way to send nothing",
		"Skill lamp-shopping: no job names it, unused for 31 days. Archive it.",
		"Job mail-check's prompt names den's way",
		"Note notes/bare.md has no description",
		"Note notes/long.md's description has 21 words",
		"Note notes/garden.md is new",
	} {
		if !strings.Contains(found, want) {
			t.Errorf("findings lack %q:\n%s", want, found)
		}
	}
	// A skill to archive is not rewritten first.
	if strings.Contains(found, "lamp-shopping has") {
		t.Errorf("an archived skill is not rewritten:\n%s", found)
	}
}

func TestRead(t *testing.T) {
	space := t.TempDir()
	cfg := config.Config{Space: space}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", space}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	write := func(path, text string) {
		t.Helper()
		path = filepath.Join(space, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	run("init", "-q")
	write("AGENTS.md", "# Memory\n\n## Soul\n\nCalm.\n\n## User\n\nLikes tea.\n\n## Notes\n\n(nothing yet)\n")
	write("notes/old.md", "---\ndescription: Old things\n---\n")
	write(".fx/skills/news/SKILL.md", "---\nname: news\n---\nReply with SILENT when nothing is new.\n")
	run("add", "-A")
	run("commit", "-qm", "start")
	// git keeps whole seconds.
	time.Sleep(1100 * time.Millisecond)
	since := time.Now()
	time.Sleep(1100 * time.Millisecond)

	write("AGENTS.md", "# Memory\n\n## Soul\n\nCalm.\n\n## User\n\nLikes tea and walks.\n\n## Notes\n\n(nothing yet)\n")
	write("notes/new.md", "# New\n")
	run("add", "-A")
	run("commit", "-qm", "reflect: walks")
	write("AGENTS.md", "# Memory\n\n## Soul\n\nCalm.\n\n## User\n\nLikes walks.\n\n## Notes\n\n(nothing yet)\n")
	run("commit", "-qam", "tidy: drop tea")

	s, err := Read(cfg, since, []skills.Use{{Name: "news"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Changed) != 1 {
		t.Errorf("want reflect's commit only, got %v", s.Changed)
	}
	if !slices.Equal(s.Added, []string{"notes/new.md"}) {
		t.Errorf("want the new note, got %v", s.Added)
	}
	if len(s.Skills) != 1 || !s.Skills[0].Quiet || s.Skills[0].Words != 11 {
		t.Errorf("wrong skills: %+v", s.Skills)
	}
	if !slices.Contains(s.Sections, Section{Name: "User", Words: 2, Limit: 250}) {
		t.Errorf("wrong sections: %+v", s.Sections)
	}
}

func TestReview(t *testing.T) {
	cfg := config.Config{State: t.TempDir()}
	now := time.Now()
	if !ReviewDue(cfg, now) {
		t.Error("a first tidy reviews every line")
	}
	if err := Reviewed(cfg, now); err != nil {
		t.Fatal(err)
	}
	if ReviewDue(cfg, now.Add(reviewDays*24*time.Hour-time.Hour)) || !ReviewDue(cfg, now.Add(reviewDays*24*time.Hour+time.Hour)) {
		t.Error("want a review every reviewDays")
	}

	found := Findings(Space{Review: true, Changed: []string{"a1b2c3d"}})
	if len(found) != 1 || !strings.HasPrefix(found[0], "Monthly review") {
		t.Errorf("a review covers the changed lines too, got %q", found)
	}
}

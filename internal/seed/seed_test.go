package seed

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/fetch"
)

func TestInitLinksBuiltinSkills(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		Space:    filepath.Join(dir, "space"),
		Archive:  filepath.Join(dir, "archive"),
		Skills:   filepath.Join(dir, "builtin"),
		FXSkills: filepath.Join(dir, "fx-skills"),
	}
	if err := Init(cfg); err != nil {
		t.Fatal(err)
	}

	// An old space holds a copy of a shipped skill and one the agent changed.
	old := "old den skill\n"
	sum := sha256.Sum256([]byte(old))
	shipped["den"] = append(shipped["den"], hex.EncodeToString(sum[:]))
	write(t, filepath.Join(cfg.Space, ".fx/skills/den/SKILL.md"), old)
	write(t, filepath.Join(cfg.Space, ".fx/skills/reflect/SKILL.md"), "changed by the agent\n")
	git(t, cfg.Space, "add", "-A")
	git(t, cfg.Space, "commit", "-q", "-m", "old copies")
	write(t, filepath.Join(cfg.Space, "notes/draft.md"), "uncommitted\n")

	write(t, filepath.Join(cfg.Skills, "web/SKILL.md"), "web\n")
	write(t, filepath.Join(cfg.FXSkills, "own/SKILL.md"), "the agent's own\n")
	if err := os.Symlink(filepath.Join(cfg.Skills, "gone"), filepath.Join(cfg.FXSkills, "gone")); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := Init(cfg); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := os.Stat(filepath.Join(cfg.Space, ".fx/skills/den")); !os.IsNotExist(err) {
		t.Fatalf("the shipped copy is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Space, ".fx/skills/reflect/SKILL.md")); err != nil {
		t.Fatalf("the changed copy is gone: %v", err)
	}
	if status := git(t, cfg.Space, "status", "--porcelain"); status != "?? notes/draft.md" {
		t.Fatalf("status %q", status)
	}

	if have, _ := os.Readlink(filepath.Join(cfg.FXSkills, "web")); have != filepath.Join(cfg.Skills, "web") {
		t.Fatalf("web links to %q", have)
	}
	if _, err := os.Lstat(filepath.Join(cfg.FXSkills, "gone")); !os.IsNotExist(err) {
		t.Fatalf("the stale link is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.FXSkills, "own/SKILL.md")); err != nil {
		t.Fatalf("the agent's skill is gone: %v", err)
	}
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestWriteRules(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		State:    filepath.Join(dir, "state"),
		Sessions: filepath.Join(dir, ".fx", "sessions", "v2"),
	}
	path := filepath.Join(dir, ".fx", "AGENTS.md")
	if err := WriteRules(cfg); err != nil {
		t.Fatal(err)
	}
	if have, _ := os.ReadFile(path); string(have) != string(rules) {
		t.Fatalf("rules %q", have)
	}

	// An unchanged file is left alone; a changed one is restored.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := WriteRules(cfg); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); !info.ModTime().Equal(old) {
		t.Fatal("an unchanged file was written again")
	}
	write(t, path, "changed by the agent\n")
	if err := WriteRules(cfg); err != nil {
		t.Fatal(err)
	}
	if have, _ := os.ReadFile(path); string(have) != string(rules) {
		t.Fatalf("not restored: %q", have)
	}

	// The user's services are named, in order.
	os.MkdirAll(cfg.State, 0o700)
	if err := fetch.SaveCustom(cfg, []fetch.Custom{{Name: "news", Host: "news.example.com", Ask: fetch.AskWrites}, {Name: "crm", Host: "crm.example.com", Ask: fetch.AskWrites}}); err != nil {
		t.Fatal(err)
	}
	if err := WriteRules(cfg); err != nil {
		t.Fatal(err)
	}
	have, _ := os.ReadFile(path)
	if !strings.HasSuffix(string(have), "these APIs, which you call through den with tokens it holds: crm, news. `den service ls` says what each one does.\n") {
		t.Fatalf("rules %q", have)
	}
}

func TestWriteRulesListsNotes(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		State:    filepath.Join(dir, "state"),
		Sessions: filepath.Join(dir, ".fx", "sessions", "v2"),
		Space:    filepath.Join(dir, "space"),
	}
	notes := filepath.Join(cfg.Space, "notes")
	write(t, filepath.Join(notes, "trips.md"), "---\ndescription: \"Planned trips and   bookings\"\n---\n# Trips\n")
	write(t, filepath.Join(notes, "garden", "plants.md"), "# What grows where\n\nTomatoes.\n")
	write(t, filepath.Join(notes, "bare.md"), "Just text.\n")
	write(t, filepath.Join(notes, "long.md"), "---\ndescription: "+strings.Repeat("word ", 40)+"\n---\n")
	write(t, filepath.Join(notes, "big.md"), "# Big\n"+strings.Repeat("word ", 1600)+"\n")
	write(t, filepath.Join(notes, "README.md"), "# notes\n")
	write(t, filepath.Join(notes, "skills", "web.md"), "# web\n")
	if err := os.Symlink(filepath.Join(dir, "state"), filepath.Join(notes, "link.md")); err != nil {
		t.Fatal(err)
	}

	if err := WriteRules(cfg); err != nil {
		t.Fatal(err)
	}
	have, _ := os.ReadFile(filepath.Join(dir, ".fx", "AGENTS.md"))
	want := "\n## Notes\n\nWhat each note in `~/space/notes` holds:\n\n" +
		"- notes/bare.md\n" +
		"- notes/big.md (1602 words): Big\n" +
		"- notes/garden/plants.md: What grows where\n" +
		"- notes/long.md: " + strings.TrimSpace(strings.Repeat("word ", 24)) + "…\n" +
		"- notes/trips.md: Planned trips and bookings\n"
	if !strings.HasSuffix(string(have), want) {
		t.Fatalf("rules end with %q", string(have)[len(rules)-1:])
	}
}

// Package tidy finds what the nightly tidy has to do in the space. den
// runs the job only when something has drifted well away from its rules,
// and tells it only what drifted, so a night with nothing to do costs
// nothing, and a skill a few words over its size is not trimmed night
// after night.
package tidy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/jobs"
	"github.com/unsady/den/internal/memory"
	"github.com/unsady/den/internal/proc"
	"github.com/unsady/den/internal/seed"
	"github.com/unsady/den/internal/skills"
)

// A skill over skillMax words is rewritten to under skillTarget, the size
// den's rules ask for. The gap between them keeps a skill that grew a little
// from being trimmed again each night.
const (
	skillTarget = 700
	skillMax    = 900
)

// A note's description has at most describeTarget words; tidy rewrites one
// over describeMax.
const (
	describeTarget = 15
	describeMax    = 20
)

// reviewDays is how often tidy checks every line of the memory, not only the
// new ones: a line can go stale with no change to it, and the memory is in
// every session. Notes and skill findings are left to the sessions that use
// them, which meet a stale line when it matters.
const reviewDays = 30

// reviewStamp, in den's state, is when tidy last checked every line.
const reviewStamp = "tidy-review"

// ReviewDue says whether a full review is due.
func ReviewDue(cfg config.Config, now time.Time) bool {
	info, err := os.Stat(filepath.Join(cfg.State, reviewStamp))
	return err != nil || now.Sub(info.ModTime()) > reviewDays*24*time.Hour
}

// Reviewed marks a full review done at now.
func Reviewed(cfg config.Config, now time.Time) error {
	path := filepath.Join(cfg.State, reviewStamp)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		return err
	}
	return os.Chtimes(path, now, now)
}

// unusedDays is how long a skill no job names waits before it is archived.
const unusedDays = 30

// Section is a section of the memory with its size in words and its limit.
// tidy trims one an eighth over the limit back to it, so a section just
// trimmed has room for new rules.
type Section struct {
	Name  string
	Words int
	Limit int
}

// limits are the sizes in words tidy brings the memory's sections back to.
var limits = map[string]int{"Soul": 130, "User": 400, "Notes": 400}

// Skill is one of the agent's own skills.
type Skill struct {
	skills.Use
	Words int
	// Quiet says the skill names den's way to send nothing, such as SILENT,
	// rather than saying it in plain words.
	Quiet bool
}

// Space is what tidy looks at.
type Space struct {
	Skills   []Skill
	Notes    []seed.Note
	Sections []Section
	Jobs     []jobs.Job
	// Changed are the commits since the last tidy that changed the memory,
	// but tidy's own, and Added the notes added since then.
	Changed []string
	Added   []string
	// Review asks for a check of every line, not only the changed ones.
	Review bool
}

// quietWord matches den's ways, past and present, to send nothing.
var quietWord = regexp.MustCompile(`\bSILENT\b|den quiet`)

// Read reads the space as the agent, with what changed since the last tidy.
// uses are how the agent's skills are used.
func Read(cfg config.Config, since time.Time, uses []skills.Use, list []jobs.Job) (Space, error) {
	s := Space{Jobs: list}
	for _, u := range uses {
		data, err := proc.ReadFile(cfg, filepath.Join(cfg.Space, ".fx", "skills", u.Name, "SKILL.md"))
		if err != nil {
			return Space{}, err
		}
		s.Skills = append(s.Skills, Skill{Use: u, Words: len(strings.Fields(string(data))), Quiet: quietWord.Match(data)})
	}

	notes, err := seed.Notes(cfg)
	if err != nil {
		return Space{}, err
	}
	s.Notes = notes

	m, err := memory.Read(cfg)
	if err != nil {
		return Space{}, err
	}
	for name, text := range map[string]string{"Soul": m.Soul, "User": m.User, "Notes": m.Notes} {
		s.Sections = append(s.Sections, Section{Name: name, Words: len(strings.Fields(text)), Limit: limits[name]})
	}
	slices.SortFunc(s.Sections, func(a, b Section) int { return strings.Compare(a.Name, b.Name) })

	after := "--since=@" + strconv.FormatInt(since.Unix(), 10)
	log, err := git(cfg, "log", after, "--format=%h %s", "--", memory.File)
	if err != nil {
		return Space{}, err
	}
	for line := range strings.Lines(log) {
		hash, subject, _ := strings.Cut(strings.TrimSpace(line), " ")
		if hash != "" && !strings.HasPrefix(subject, "tidy") {
			s.Changed = append(s.Changed, hash)
		}
	}

	added, err := git(cfg, "log", after, "--diff-filter=A", "--name-only", "--format=", "--", "notes")
	if err != nil {
		return Space{}, err
	}
	for path := range strings.Lines(added) {
		path = strings.TrimSpace(path)
		exists := slices.ContainsFunc(notes, func(n seed.Note) bool { return n.Path == path })
		if exists && !slices.Contains(s.Added, path) {
			s.Added = append(s.Added, path)
		}
	}
	slices.Sort(s.Added)
	return s, nil
}

// git runs git in the space as the agent and returns what it printed.
func git(cfg config.Config, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd, err := proc.Command(ctx, cfg, "git", append([]string{"-C", cfg.Space}, args...)...)
	if err != nil {
		return "", err
	}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(out), nil
}

// Findings lists what tidy has to do in s, one task a line, or nothing.
func Findings(s Space) []string {
	var found []string
	for _, sec := range s.Sections {
		if sec.Words > sec.Limit+sec.Limit/8 {
			found = append(found, fmt.Sprintf("The %s section of AGENTS.md has %d words: bring it to at most %d.", sec.Name, sec.Words, sec.Limit))
		}
	}
	switch {
	case s.Review:
		found = append(found, "Monthly review: check every line of the Soul, User, and Notes sections of AGENTS.md.")
	case len(s.Changed) > 0:
		found = append(found, fmt.Sprintf("AGENTS.md changed since the last tidy: check the lines `git show %s -- AGENTS.md` added.",
			strings.Join(s.Changed, " ")))
	}

	for _, sk := range s.Skills {
		switch {
		case len(sk.Jobs) == 0 && sk.Days > unusedDays:
			found = append(found, fmt.Sprintf("Skill %s: no job names it, unused for %d days. Archive it.", sk.Name, sk.Days))
			continue
		case sk.Words > skillMax:
			found = append(found, fmt.Sprintf("Skill %s has %d words: rewrite it to under %d.", sk.Name, sk.Words, skillTarget))
		}
		if sk.Quiet {
			found = append(found, fmt.Sprintf("Skill %s names den's way to send nothing: say it in plain words.", sk.Name))
		}
	}
	for _, j := range s.Jobs {
		if quietWord.MatchString(j.Prompt) {
			found = append(found, fmt.Sprintf("Job %s's prompt names den's way to send nothing: say it in plain words with `den job edit`.", j.Name))
		}
	}

	for _, n := range s.Notes {
		words := len(strings.Fields(n.Description))
		switch {
		case n.Description == "":
			found = append(found, fmt.Sprintf("Note %s has no description: add one of at most %d words.", n.Path, describeTarget))
		case words > describeMax:
			found = append(found, fmt.Sprintf("Note %s's description has %d words: shorten it to at most %d.", n.Path, words, describeTarget))
		}
	}
	for _, path := range s.Added {
		found = append(found, fmt.Sprintf("Note %s is new: if an older note covers the same topic, merge them.", path))
	}
	return found
}

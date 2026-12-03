// Package skills tells how the agent's own skills are used.
package skills

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"github.com/unsady/den/internal/jobs"
)

// Use is how one of the agent's own skills is used.
type Use struct {
	Name string
	// Days is how long ago a session last opened or changed the skill.
	Days int
	// Jobs are the jobs whose prompts name the skill.
	Jobs []string
}

// Uses lists the skills in dir, the longest unused first. A skill counts
// as used when a session last named it or when its SKILL.md last changed,
// whichever is later.
func Uses(dir string, used map[string]time.Time, list []jobs.Job, now time.Time) ([]Use, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*", "SKILL.md"))
	if err != nil {
		return nil, err
	}

	var uses []Use
	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil {
			continue
		}

		name := filepath.Base(filepath.Dir(file))
		last := info.ModTime()
		if used[name].After(last) {
			last = used[name]
		}

		u := Use{Name: name, Days: max(0, int(now.Sub(last).Hours()/24))}
		named := regexp.MustCompile(`(^|[^\w-])` + regexp.QuoteMeta(name) + `([^\w-]|$)`)
		for _, j := range list {
			if named.MatchString(j.Prompt) {
				u.Jobs = append(u.Jobs, j.Name)
			}
		}
		uses = append(uses, u)
	}

	sort.SliceStable(uses, func(a, b int) bool { return uses[a].Days > uses[b].Days })
	return uses, nil
}

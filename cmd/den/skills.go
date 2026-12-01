package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/unsady/den/internal/client"
	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/jobs"
	"github.com/unsady/den/internal/sessions"
)

// skillUse is how one of the agent's own skills is used.
type skillUse struct {
	Name string
	// Days is how long ago a session last opened or changed the skill.
	Days int
	// Jobs are the jobs whose prompts name the skill.
	Jobs []string
}

func skillsCommand(cfg config.Config, args []string) error {
	if len(args) > 0 {
		return errors.New("skills takes no arguments")
	}

	c := client.New(cfg)
	var list []jobs.Job
	if err := c.Do(http.MethodGet, "/jobs", nil, &list); err != nil {
		return err
	}

	// den's own jobs read skills to keep them, which is no use of them.
	var upkeep []string
	if err := c.Do(http.MethodGet, "/sessions/runs?own", nil, &upkeep); err != nil {
		return err
	}
	skip := make(map[string]bool, len(upkeep))
	for _, id := range upkeep {
		skip[id] = true
	}

	used, err := sessions.SkillsUsed(cfg.Sessions, skip)
	if err != nil {
		return err
	}

	uses, err := skillUses(filepath.Join(cfg.Space, ".fx", "skills"), used, list, time.Now())
	if err != nil {
		return err
	}
	if len(uses) == 0 {
		fmt.Println("no skills of your own")
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tDAYS UNUSED\tJOBS")
	for _, u := range uses {
		names := "-"
		if len(u.Jobs) > 0 {
			names = strings.Join(u.Jobs, ", ")
		}
		fmt.Fprintf(w, "%s\t%d\t%s\n", u.Name, u.Days, names)
	}
	return w.Flush()
}

// skillUses lists the skills in dir, the longest unused first. A skill counts
// as used when a session last named it or when its SKILL.md last changed,
// whichever is later.
func skillUses(dir string, used map[string]time.Time, list []jobs.Job, now time.Time) ([]skillUse, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*", "SKILL.md"))
	if err != nil {
		return nil, err
	}

	var uses []skillUse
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

		u := skillUse{Name: name, Days: max(0, int(now.Sub(last).Hours()/24))}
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

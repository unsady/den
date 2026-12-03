package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/unsady/den/internal/client"
	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/jobs"
	"github.com/unsady/den/internal/sessions"
	"github.com/unsady/den/internal/skills"
)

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

	uses, err := skills.Uses(filepath.Join(cfg.Space, ".fx", "skills"), used, list, time.Now())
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

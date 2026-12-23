package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/unsady/den/internal/api"
	"github.com/unsady/den/internal/approve"
	"github.com/unsady/den/internal/proc"
	"github.com/unsady/den/internal/runner"
	"github.com/unsady/den/internal/store"
)

// The kinds of runs den keeps in its background.
const (
	mapKind = "den map"
	runKind = "den run"
)

// runLimit is how long a den run may go on before den stops it.
var runLimit = 24 * time.Hour

// RunRequest is the body of POST /run: a command for den to run in its
// background, so the agent's turn need not wait for it.
type RunRequest struct {
	// Title says in a few words what the command does, for the user.
	Title   string `json:"title"`
	Command string `json:"command"`
	Dir     string `json:"dir"`
	// Session is the DEN_SESSION of the agent, which den tells when the
	// command ends.
	Session string `json:"session"`
}

// RunReply answers POST /run.
type RunReply struct {
	// ID names the run for den run stop, and Log is where its output goes.
	ID  string `json:"id,omitempty"`
	Log string `json:"log,omitempty"`
	// Here says the agent runs the command itself and waits for it: a
	// job's reply is the job's result, which needs the command's.
	Here bool `json:"here,omitempty"`
}

// RunInfo is a den run that goes on, as GET /run lists it.
type RunInfo struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	Session string    `json:"session"`
	Started time.Time `json:"started"`
}

// serveRun starts a command as the agent, in its folder and session, and
// tells the session when it ends.
func (d *daemon) serveRun(w http.ResponseWriter, r *http.Request) error {
	var req RunRequest
	if err := api.Decode(w, r, &req, 1<<20); err != nil {
		return err
	}
	if strings.TrimSpace(req.Command) == "" {
		return api.Errorf(http.StatusBadRequest, "den run needs a command")
	}
	if strings.TrimSpace(req.Title) == "" {
		return api.Errorf(http.StatusBadRequest, "den run needs a title that says what the command does")
	}

	s, err := d.db.Session(d.ctx, req.Session)
	if err != nil {
		return api.Errorf(http.StatusBadRequest, "den cannot tell which session runs it: DEN_SESSION names none it has: %w", err)
	}
	if s.Kind == store.KindJob {
		return api.JSON(w, http.StatusOK, RunReply{Here: true})
	}

	id := strings.ToLower(rand.Text()[:8])
	ctx, cancel := context.WithTimeout(d.ctx, runLimit)
	// The shell, running as the agent, makes the log, so the log is the
	// agent's own, and drops the logs of runs a week old.
	script := `dir="$HOME/.cache/den/runs"; mkdir -p "$dir" && find "$dir" -name '*.log' -mtime +7 -delete; exec >"$dir/$DEN_RUN.log" 2>&1` + "\n" + req.Command
	cmd, err := proc.Command(ctx, d.cfg, "bash", "-c", script)
	if err != nil {
		cancel()
		return err
	}
	cmd.Dir = req.Dir
	cmd.Env = append(runner.SessionEnv(cmd.Env, req.Session), "DEN_RUN="+id)
	if err := cmd.Start(); err != nil {
		cancel()
		return fmt.Errorf("den run: %w", err)
	}

	log := home(cmd.Env) + "/.cache/den/runs/" + id + ".log"
	var stopped atomic.Value
	run := &backgroundRun{kind: runKind, session: req.Session, label: label(req.Title), stop: func(who string) {
		stopped.CompareAndSwap(nil, who)
		cancel()
	}}
	d.runStarted(id, run)
	d.wg.Go(func() {
		defer cancel()
		err := cmd.Wait()
		d.runEnded(id)
		who, _ := stopped.Load().(string)
		d.runDone(id, run, log, err, ctx.Err(), who)
	})
	return api.JSON(w, http.StatusAccepted, RunReply{ID: id, Log: log})
}

// runDone tells the run's session how its command ended, with the end of
// its output. stopped says who stopped it, "" for no one.
func (d *daemon) runDone(id string, run *backgroundRun, log string, err, ended error, stopped string) {
	took := time.Since(run.started).Round(time.Second)
	var how string
	var exit *exec.ExitError
	switch {
	case d.ctx.Err() != nil:
		how = "was stopped when den restarted, after " + took.String()
	case stopped != "":
		how = "was stopped " + stopped + ", after " + took.String()
	case errors.Is(ended, context.DeadlineExceeded):
		how = "was stopped after " + runLimit.String() + ", the most a den run may take"
	case errors.As(err, &exit):
		how = fmt.Sprintf("failed with exit code %d after %s", exit.ExitCode(), took)
	case err != nil:
		how = fmt.Sprintf("failed after %s: %v", took, err)
	default:
		how = "ended after " + took.String()
	}

	agent := fmt.Sprintf("[den: den run %s, %q, %s. The end of its output is quoted below; all of it is in %s. %s]\n%s",
		id, run.label, how, log, approve.Done, approve.Quote(d.tailLog(log, 4000)))
	user := fmt.Sprintf("🗂 %s %s", run.label, how)
	if d.ctx.Err() != nil {
		// The questions den holds reports for do not outlive it, so den
		// tells the session now, for its first turn after den starts.
		d.tell(run.session, agent, user)
		return
	}
	d.report(run.session, agent, user)
}

// serveRunStop stops a den run for the agent.
func (d *daemon) serveRunStop(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		ID string `json:"id"`
	}
	if err := api.Decode(w, r, &req, 1<<10); err != nil {
		return err
	}

	if err := d.stopRun(req.ID, "as asked"); err != nil {
		return err
	}
	return api.JSON(w, http.StatusOK, map[string]bool{"stopped": true})
}

// stopRun stops the den run id. who is what its session hears after "was
// stopped", such as "by the user".
func (d *daemon) stopRun(id, who string) error {
	d.mu.Lock()
	run, ok := d.runs[id]
	d.mu.Unlock()
	if !ok || run.kind != runKind {
		return api.Errorf(http.StatusNotFound, "no den run %s goes on", id)
	}
	run.stop(who)
	return nil
}

// serveRuns lists the den runs that go on, the oldest first.
func (d *daemon) serveRuns(w http.ResponseWriter, r *http.Request) error {
	d.mu.Lock()
	list := []RunInfo{}
	for id, run := range d.runs {
		if run.kind == runKind {
			list = append(list, RunInfo{ID: id, Title: run.label, Session: run.session, Started: run.started})
		}
	}
	d.mu.Unlock()
	slices.SortFunc(list, func(a, b RunInfo) int { return a.Started.Compare(b.Started) })
	return api.JSON(w, http.StatusOK, list)
}

// label is the start of a title's first line, for den's lines and
// messages about its run.
func label(command string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(command), "\n")
	if utf8.RuneCountInString(line) <= 60 {
		return line
	}
	return string([]rune(line)[:60]) + "…"
}

// home is HOME in env, the agent's home.
func home(env []string) string {
	for _, kv := range slices.Backward(env) {
		if v, ok := strings.CutPrefix(kv, "HOME="); ok {
			return v
		}
	}
	return ""
}

// tailLog is the end of a run's log, at most n bytes, from a line's start.
// The agent's tail reads it: the log is in the agent's home, where the
// agent can put a link to a file only root may read in its place.
func (d *daemon) tailLog(log string, n int) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd, err := proc.Command(ctx, d.cfg, "tail", "-c", strconv.Itoa(n+1), log)
	if err != nil {
		return ""
	}
	out, _ := cmd.Output()
	return tail(string(out), n)
}

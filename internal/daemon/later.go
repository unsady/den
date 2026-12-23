package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/unsady/den/internal/api"
	"github.com/unsady/den/internal/approve"
	"github.com/unsady/den/internal/mapper"
	"github.com/unsady/den/internal/proc"
	"github.com/unsady/den/internal/store"
)

// serveMap asks the user to allow a den map run. A run the user allowed for
// good goes on at once. Otherwise the command returns, so the agent's turn
// does not have to wait for the user, and den runs the command again as the
// agent once they allow it.
func (d *daemon) serveMap(w http.ResponseWriter, r *http.Request) error {
	var req MapRequest
	if err := api.Decode(w, r, &req, 1<<20); err != nil {
		return err
	}

	if strings.TrimSpace(req.Title) == "" {
		return api.Errorf(http.StatusBadRequest, "den map needs a title that says what the run does")
	}
	if req.Run != "" {
		d.mu.Lock()
		granted, ok := d.grants[req.Run]
		delete(d.grants, req.Run)
		d.mu.Unlock()
		// The grant covers the run the user saw, not another one.
		if !ok || !sameRun(granted, req) {
			return api.Errorf(http.StatusForbidden, "this run was not allowed")
		}
		return api.JSON(w, http.StatusOK, MapReply{Allowed: true})
	}

	// den tells the agent's session what came of the run, so it runs only
	// for a session den has.
	s, err := d.db.Session(d.ctx, req.Session)
	if err != nil {
		return api.Errorf(http.StatusBadRequest, "den cannot tell which session runs it: DEN_SESSION names none it has: %w", err)
	}

	model := req.Provider + "/" + req.Model
	what := fmt.Sprintf("den map: %d items with %s", req.Items, model)
	effort := mapper.Effort(req.Provider, req.Effort)
	if effort == "" {
		effort = "default"
	}
	// What the run does comes first, then what it runs on; the file is the
	// agent's business.
	summary := fmt.Sprintf("Run a model on %d items", req.Items)
	task := firstSentence(req.Instructions)
	setup := fmt.Sprintf("⚙︎ %s · %s\nProvider: %s\nThreads: %d", req.Model, effort, req.Provider, req.Workers)
	text, body := "🗂 "+summary+"\n\n"+setup, setup
	if task != "" {
		text = "🗂 " + summary + "\n" + task + "\n\n" + setup
		body = task + "\n\n" + setup
	}
	q := approve.Question{Text: text, What: what, Source: "den map", Summary: summary, Body: body, Rule: "map " + model, Label: "den map with " + model, Session: req.Session}
	waiting, err := d.later(q, func(err error) { d.mapLater(req, what, err) })
	switch {
	case err != nil:
		return api.Status(http.StatusServiceUnavailable, err)
	case waiting:
		return api.JSON(w, http.StatusAccepted, MapReply{Waiting: true})
	case s.Kind != store.KindJob:
		// A run goes on in den's background even when a rule allows it, so
		// the user can talk to the agent meanwhile. A job's agent runs its
		// own: its reply is the job's result, which needs the run's.
		go d.mapLater(req, what, nil)
		return api.JSON(w, http.StatusAccepted, MapReply{Started: true})
	default:
		return api.JSON(w, http.StatusOK, MapReply{Allowed: true})
	}
}

func sameRun(a, b MapRequest) bool {
	return a.Title == b.Title && a.Provider == b.Provider && a.Model == b.Model && a.Effort == b.Effort && a.Workers == b.Workers &&
		a.Items == b.Items && a.File == b.File && a.Instructions == b.Instructions
}

// mapLater runs the command the user allowed, as the agent, and says what
// came of it, or that the user did not allow it.
func (d *daemon) mapLater(req MapRequest, what string, answer error) {
	if answer != nil {
		d.report(req.Session, fmt.Sprintf("[den: %s did not run: %v.]", what, answer), "")
		return
	}
	if d.ctx.Err() != nil {
		return
	}

	run := rand.Text()
	d.mu.Lock()
	d.grants[run] = req
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.grants, run)
		d.mu.Unlock()
	}()
	ctx, cancel := context.WithCancel(d.ctx)
	defer cancel()
	shown := &backgroundRun{kind: mapKind, session: req.Session, label: label(req.Title), total: req.Items, cancel: cancel}
	d.runStarted(run, shown)

	d.wg.Add(1)
	defer d.wg.Done()
	out, summary, err := d.agentCommand(ctx, req.Dir, append([]string{"map", "--run", run}, req.Args...)...)
	d.runEnded(run)
	if d.ctx.Err() != nil {
		// The questions den holds reports for do not outlive it, so den
		// tells the session now, for its first turn after den starts.
		d.tell(req.Session, fmt.Sprintf("[den: %s stopped: den restarted. Run it again with --resume, which keeps the answers it has.]", what), "🗂 "+label(req.Title)+" stopped: den restarted")
		return
	}
	if err != nil && shown.stopped != "" {
		d.report(req.Session, fmt.Sprintf("[den: %s was stopped %s. With --resume, a new run keeps the answers it has.]", what, shown.stopped), "🗂 "+label(req.Title)+" was stopped")
		return
	}
	// The agent gets the run's summary alone: the progress lines only told
	// the user how far it was.
	text := fmt.Sprintf("[den: %s ran. Its output is quoted below; the user saw only how far it went. %s]\n%s", what, approve.Done, approve.Quote(summary))
	user := "🗂 " + label(req.Title) + " ran"
	if err != nil {
		text = fmt.Sprintf("[den: %s failed: %v. Its output is quoted below.]\n%s", what, err, approve.Quote(out))
		user = fmt.Sprintf("🗂 %s failed: %v", label(req.Title), err)
	} else if first, _, _ := strings.Cut(summary, "\n"); first != "" {
		// The summary's first line says how many items it answered; the
		// progress went to den's message about runs, not to the output.
		user = "🗂 " + label(req.Title) + " · " + first
	}
	d.report(req.Session, text, user)
}

// agentCommand runs den as the agent in dir. It returns all it printed,
// the last lines when it printed much, and its stdout apart.
func (d *daemon) agentCommand(ctx context.Context, dir string, args ...string) (string, string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	cmd, err := proc.Command(ctx, d.cfg, exe, args...)
	if err != nil {
		return "", "", err
	}
	cmd.Dir = dir
	var all, stdout bytes.Buffer
	cmd.Stdout = io.MultiWriter(&all, &stdout)
	cmd.Stderr = &all
	err = cmd.Run()
	return tail(all.String(), 4000), strings.TrimSpace(stdout.String()), err
}

// tail keeps the end of text, at most n bytes, from a line's start.
func tail(text string, n int) string {
	text = strings.TrimSpace(text)
	if len(text) <= n {
		return text
	}
	text = text[len(text)-n:]
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[i+1:]
	}
	return "…\n" + text
}

// report tells session what came of an action its agent took, as a new
// turn there. When den no longer has the session, such as one the user
// deleted meanwhile, den tells the user user instead, and nothing when it
// is empty, such as for an action the user denied: the question already
// says so.
//
// A session comes from the agent, as DEN_SESSION or what den sets from it,
// and the agent can name any, so a session only ever says where den's
// answer goes: it must never allow an action or reach a secret.
//
// While session has other questions open, den holds the report and tells
// it with theirs once the last is settled.
func (d *daemon) report(session, agent, user string) {
	if d.reports.keep(session, agent, user) {
		return
	}
	d.tell(session, agent, user)
}

// tell tells session's agent, or the user, as report says.
func (d *daemon) tell(session, agent, user string) {
	if d.chat.Tell(session, agent, user) {
		return
	}
	if user == "" {
		return
	}
	if err := d.notify(session, user); err != nil {
		log.Printf("report: %v", err)
	}
}

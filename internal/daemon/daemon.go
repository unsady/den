// Package daemon runs den's scheduler and Telegram chat, and serves the CLI
// over a unix socket.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/unsady/den/internal/app"
	"github.com/unsady/den/internal/approve"
	"github.com/unsady/den/internal/chat"
	"github.com/unsady/den/internal/claude"
	"github.com/unsady/den/internal/codex"
	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/db"
	"github.com/unsady/den/internal/events"
	"github.com/unsady/den/internal/fetch"
	"github.com/unsady/den/internal/gitproxy"
	"github.com/unsady/den/internal/google"
	"github.com/unsady/den/internal/grok"
	"github.com/unsady/den/internal/jobs"
	"github.com/unsady/den/internal/mail"
	"github.com/unsady/den/internal/memory"
	"github.com/unsady/den/internal/models"
	"github.com/unsady/den/internal/notify"
	"github.com/unsady/den/internal/proc"
	"github.com/unsady/den/internal/push"
	"github.com/unsady/den/internal/runner"
	"github.com/unsady/den/internal/search"
	"github.com/unsady/den/internal/seed"
	"github.com/unsady/den/internal/sessions"
	"github.com/unsady/den/internal/skills"
	"github.com/unsady/den/internal/store"
	"github.com/unsady/den/internal/tidy"
	"github.com/unsady/den/internal/transcribe"
	"github.com/unsady/den/internal/usage"
)

const tick = 15 * time.Second

// defaultJobs are den's own jobs: the nightly review, and the tidying of
// the space after it.
var defaultJobs = []jobs.Job{
	{Name: reflectJob, Title: "Reflect", Schedule: "0 4 * * *", Prompt: "Use the reflect skill."},
	{Name: tidyJob, Title: "Tidy", Schedule: "0 5 * * *", Prompt: "Use the tidy skill."},
}

// den's own jobs' names.
const (
	reflectJob = "nightly-reflect"
	tidyJob    = "nightly-tidy"
)

type daemon struct {
	// ctx ends when den stops what runs; stopping closes first, when den
	// is told to stop and starts no new work.
	ctx      context.Context
	stopping <-chan struct{}
	cfg      config.Config
	store    *jobs.Store
	// db keeps the sessions and the rest of den's own state.
	db    *store.Store
	usage *usage.Store
	ask   *approve.Asker
	// reports hold what came of a session's actions until all it asked
	// about are settled.
	reports reports
	fetch   *fetch.Fetcher
	search  *search.Searcher
	google  *google.Google
	models  *models.Models
	chat    *chat.Chat
	// events tell the app what happens.
	events *events.Hub

	mu      sync.Mutex
	running map[string]bool
	// grants are the den map runs the user allowed, by the grant den
	// started each with.
	grants map[string]MapRequest
	// maps are the den map runs going on in den's background, by grant,
	// and mapsChanged says the chat's message about them is out of date.
	maps        map[string]*mapRun
	mapsChanged bool
	mapsShown   bool
	// mapsWake shows a run that started or ended at once, rather than at
	// the next edit of the message.
	mapsWake chan struct{}
	wg       sync.WaitGroup
	// slots limit how many jobs run at once.
	slots chan struct{}
}

// DrainTime is how long den waits, once told to stop, for the turns and
// jobs that run to end before it stops them. den's host command gives the
// container a little longer to stop.
const DrainTime = 5 * time.Minute

func Serve(cfg config.Config) error {
	// A signal stops new work; ctx ends once what runs ended, or after
	// DrainTime, and stops the rest.
	signaled, unsignal := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer unsignal()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	if err := os.MkdirAll(cfg.State, 0o755); err != nil {
		return err
	}
	// The secrets are den's alone. The folder is made here, not in the
	// image, because the state is a volume that hides what the image has.
	if err := os.MkdirAll(cfg.Secrets, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(cfg.Secrets, 0o700); err != nil {
		return err
	}

	if _, err := notify.Load(cfg); err != nil {
		log.Printf("notifications are off until secrets arrive: %v", err)
	}

	if err := proc.OwnHome(cfg); err != nil {
		log.Printf("agent home: %v", err)
	}
	initSpace(ctx, cfg)
	if err := seed.WriteContext(cfg); err != nil {
		log.Printf("context: %v", err)
	}
	go func() {
		if err := transcribe.Prepare(ctx, cfg); err != nil {
			log.Printf("transcribe: %v", err)
		}
	}()
	if err := claude.Sweep(cfg); err != nil {
		log.Printf("claude: %v", err)
	}
	if c := claude.New(cfg); c.Connected() {
		if err := c.Register(); err != nil {
			log.Printf("claude: %v", err)
		}
		go func() {
			if err := c.Install(ctx); err != nil {
				log.Printf("claude: %v", err)
			}
		}()
	}

	db, err := store.Open(filepath.Join(cfg.State, store.File))
	if err != nil {
		return err
	}
	defer db.Close()
	jobStore := jobs.New(db)
	if err := addDefaultJobs(ctx, db, jobStore); err != nil {
		return err
	}

	ln, err := listen(cfg.Socket)
	if err != nil {
		return err
	}

	d := &daemon{
		ctx:      ctx,
		stopping: signaled.Done(),
		cfg:      cfg,
		store:    jobStore,
		db:       db,
		usage:    usage.Open(cfg.State),
		ask:      approve.New(cfg),
		running:  map[string]bool{},
		grants:   map[string]MapRequest{},
		maps:     map[string]*mapRun{},
		mapsWake: make(chan struct{}, 1),
		reports:  reports{open: map[string]int{}, held: map[string][]report{}},
		slots:    make(chan struct{}, jobSlots(cfg)),
	}
	// Jobs run on the chat's models, and what the user allowed later goes
	// to the chat's agent, so the chat exists before either starts.
	d.chat = chat.New(cfg, d, d.usage, db)
	d.events = d.chat.Events
	d.ask.Events = d.events
	d.ask.Label = d.chat.Label
	d.google = google.New(cfg)
	later := d.later
	d.fetch = fetch.New(cfg, later, d.google)
	d.fetch.Note = d.ask.Note
	d.fetch.Report = d.report
	d.fetch.Known = d.chat.Known
	go func() {
		m := mail.New(cfg, later)
		m.Report = d.report
		m.Known = d.chat.Known
		if err := m.Serve(ctx); err != nil {
			log.Printf("mail: %v", err)
		}
	}()
	go func() {
		git := gitproxy.New(cfg, later)
		git.Note = d.ask.Note
		git.Report = d.report
		git.Known = d.chat.Known
		if err := git.Serve(ctx); err != nil {
			log.Printf("git: %v", err)
		}
	}()
	// A new home folder lacks fx's stand-in Codex session.
	if err := codex.New(cfg).Stand(); err != nil {
		log.Printf("codex: %v", err)
	}
	if err := grok.New(cfg).Stand(); err != nil {
		log.Printf("grok: %v", err)
	}
	d.models = models.New(cfg)
	d.models.Restore()
	if codex.New(cfg).Connected() {
		go subscriptionModel(ctx, cfg, d.models, "codex")
	}
	if grok.New(cfg).Connected() {
		go subscriptionModel(ctx, cfg, d.models, "grok")
	}
	go func() {
		if err := d.models.Serve(ctx.Done()); err != nil {
			log.Printf("models: %v", err)
		}
	}()
	d.search = search.New(cfg)

	srv := &http.Server{Handler: d.routes()}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	go func() {
		<-signaled.Done()
		// A second signal stops den at once.
		unsignal()
		d.drain(DrainTime)
		stop()
	}()

	go d.loop()
	go d.backups()
	go d.exports()
	d.wg.Go(func() { d.chat.Run(ctx) })
	go push.New(cfg).Run(ctx, d.events)
	go func() {
		a := app.New(cfg, d.chat, d.ask, d.deleteSession, d.events)
		if err := a.Serve(ctx, fmt.Sprintf(":%d", app.Port)); err != nil {
			log.Printf("app: %v", err)
		}
	}()

	log.Printf("den is listening on %s", cfg.Socket)
	err = srv.Serve(ln)
	d.wg.Wait()
	d.ask.Drain()
	if err := d.models.Close(); err != nil {
		log.Printf("claude: %v", err)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// initSpace runs `den init` as the agent, so the space belongs to it.
func initSpace(ctx context.Context, cfg config.Config) {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("init space: %v", err)
		return
	}

	cmd, err := proc.Command(ctx, cfg, exe, "init")
	if err != nil {
		log.Printf("init space: %v", err)
		return
	}

	out, err := cmd.CombinedOutput()
	if s := strings.TrimSpace(string(out)); s != "" {
		log.Print(s)
	}
	if err != nil {
		log.Printf("init space: %v", err)
	}
}

func listen(socket string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(socket), 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(socket)

	ln, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	// The agent's CLI connects as another user.
	if err := os.Chmod(socket, 0o666); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

func (d *daemon) loop() {
	t := time.NewTicker(tick)
	defer t.Stop()

	for {
		d.runDue()
		d.archiveIdle()
		select {
		case <-d.ctx.Done():
			return
		case <-t.C:
		}
	}
}

// drain stops new turns and jobs, and waits up to limit for the ones that
// run to end.
func (d *daemon) drain(limit time.Duration) {
	d.chat.Drain()
	if d.idle() {
		return
	}

	log.Printf("den is stopping: waiting up to %s for the turns and jobs that run", limit)
	deadline := time.Now().Add(limit)
	for !d.idle() && time.Now().Before(deadline) {
		time.Sleep(time.Second)
	}
	if !d.idle() {
		log.Printf("den is stopping: stopping what still runs")
	}
}

// idle says whether no turn and no job runs or waits for a slot.
func (d *daemon) idle() bool {
	d.mu.Lock()
	jobs := len(d.running)
	d.mu.Unlock()
	return jobs == 0 && d.chat.Idle()
}

func (d *daemon) runDue() {
	select {
	case <-d.stopping:
		// Jobs due meanwhile run after den starts again.
		return
	default:
	}
	due, err := d.store.TakeDue(time.Now(), d.isRunning)
	if err != nil {
		log.Printf("scheduler: %v", err)
	}
	for _, j := range due {
		d.start(j)
	}
	// Taking a one-time job removes it, so the apps read the jobs again.
	if slices.ContainsFunc(due, func(j jobs.Job) bool { return j.Once }) {
		d.chat.JobsChanged()
	}
}

// jobSlots is how many jobs may run at once.
func jobSlots(cfg config.Config) int {
	if cfg.Jobs > 0 {
		return cfg.Jobs
	}
	return 2
}

func (d *daemon) isRunning(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.running[id]
}

// acquire waits for a free slot to run j, and says false when den stops
// first.
func (d *daemon) acquire(j jobs.Job) bool {
	select {
	case d.slots <- struct{}{}:
		return true
	default:
	}

	log.Printf("job %s: waiting for a free slot (%d running)", j.Name, len(d.slots))
	select {
	case d.slots <- struct{}{}:
		return true
	case <-d.stopping:
		log.Printf("job %s: den stopped before a slot was free", j.Name)
		return false
	}
}

// start runs j in the background unless it is already running.
func (d *daemon) start(j jobs.Job) bool {
	d.mu.Lock()
	if d.running[j.Name] {
		d.mu.Unlock()
		return false
	}
	d.running[j.Name] = true
	d.mu.Unlock()

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer func() {
			d.mu.Lock()
			delete(d.running, j.Name)
			d.mu.Unlock()
		}()

		// The job counts as running while it waits, so it does not start twice.
		if !d.acquire(j) {
			return
		}
		defer func() { <-d.slots }()

		// The nightly review reads the conversations in parts, and goes on
		// with the next part while one is left and the last one moved on.
		for part := 1; ; part++ {
			reviewed := d.reviewed()
			run := d.run(j)
			if j.Name != reflectJob || run.Error != "" || part == maxParts || d.stopped() {
				break
			}
			if !d.reviewed().After(reviewed) || !d.unreviewed() {
				break
			}
			log.Printf("job %s: more conversations to review, running part %d", j.Name, part+1)
		}
	}()
	return true
}

// run runs j once in a session of its own, delivers its reply, and keeps
// the run.
func (d *daemon) run(j jobs.Job) jobs.Run {
	log.Printf("job %s: started", j.Name)
	choice := d.chat.Choice(d.ctx, j.Slot)
	review := false
	if j.Name == tidyJob {
		review = tidy.ReviewDue(d.cfg, time.Now())
		found, err := d.tidyFindings(review)
		if err != nil || len(found) == 0 {
			return d.skip(j, err)
		}
		j.Prompt += "\n\nWhat den found to do, all of it:\n\n- " + strings.Join(found, "\n- ")
	}
	// The nightly review gets the conversations in its prompt rather than
	// a file to read, which a model may skim with grep and miss most of.
	var digest sessions.Digest
	if j.Name == reflectJob {
		var err error
		digest, err = d.digest(choice)
		if err != nil || digest.Count == 0 {
			// Runs of jobs alone hold nothing to review.
			if err == nil && !digest.End.IsZero() {
				d.review(digest.End)
			}
			return d.skip(j, err)
		}
		j.Prompt += "\n\nThe conversations since the last review, the oldest first:\n\n" + digest.Text
	}
	// The run's session is in the store before it runs, so what its
	// commands report goes there, and it is not deleted meanwhile.
	session := store.NewID()
	var run jobs.Run
	stamp := memory.Stamp(d.cfg)
	err := d.db.AddSession(d.ctx, store.Session{
		ID: session, Kind: store.KindJob, Job: j.Name, Title: j.Title,
		Choice: store.Choice{Provider: choice.Provider, Model: choice.Model, Effort: choice.Effort},
	})
	if err != nil {
		run = jobs.Run{Job: j.Name, Started: time.Now(), Error: fmt.Sprintf("den could not keep its session: %v", err)}
	} else {
		release := d.chat.Occupy(session)
		run = runner.Run(d.ctx, d.cfg, j, choice, session)
		release()
		if d.ctx.Err() != nil && run.Error != "" {
			run.Error = "den restarted before the run ended"
		}
	}

	// A job's reply that ends with SILENT sends nothing, even with text
	// above it: that text is mostly a status the job was told to leave
	// out, and no one waits for it.
	_, quiet := runner.Unsaid(run.Output)
	note := chat.MemoryNote(memory.Changed(d.cfg, stamp), d.chat.Remembered(run.SessionID, run.Started))
	run.Delivered = d.deliver(j, run, quiet, note)
	// A run that has nothing for the user leaves nothing to go on
	// with, so its session goes. One den failed to send keeps it, and
	// so does one with an action that waits for the user, since den
	// tells its agent what came of it there.
	if silent(j, run, quiet) && run.SessionID != "" && !d.reports.waits(run.SessionID) {
		if _, err := d.deleteSession(d.ctx, run.SessionID); err != nil {
			log.Printf("job %s: delete session: %v", j.Name, err)
		}
		run.SessionID = ""
	}
	if run.InputTokens > 0 || run.OutputTokens > 0 {
		d.usage.Add("jobs", time.Now(), run.InputTokens, run.OutputTokens)
	}

	if !digest.End.IsZero() && run.Error == "" {
		d.review(digest.End)
	}
	if review && run.Error == "" {
		if err := tidy.Reviewed(d.cfg, run.Started); err != nil {
			log.Printf("job %s: %v", j.Name, err)
		}
	}

	if err := d.store.Finish(run); err != nil {
		log.Printf("job %s: save run: %v", j.Name, err)
	}
	// The apps' jobs page shows how the run ended.
	d.chat.JobsChanged()
	log.Printf("job %s: %s in %s", j.Name, run.Status(), run.Duration)
	return run
}

// skip keeps a run of j that den ended before its agent started: there was
// nothing to do, or err says why den could not tell.
func (d *daemon) skip(j jobs.Job, err error) jobs.Run {
	run := jobs.Run{Job: j.Name, Started: time.Now(), Output: "Nothing to do."}
	if err != nil {
		run.Output = ""
		run.Error = fmt.Sprintf("den could not look over the space: %v", err)
		run.Delivered = d.deliver(j, run, false, nil)
	}
	if err := d.store.Finish(run); err != nil {
		log.Printf("job %s: save run: %v", j.Name, err)
	}
	d.chat.JobsChanged()
	log.Printf("job %s: %s, the agent did not start", j.Name, run.Status())
	return run
}

// tidyFindings lists what the nightly tidy has to do, given what changed
// since its last run that did not fail, and a check of every line when
// review says so.
func (d *daemon) tidyFindings(review bool) ([]string, error) {
	since := time.Now().Add(-7 * 24 * time.Hour)
	runs, err := d.store.Runs(tidyJob, 20)
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(runs, func(r jobs.Run) bool { return r.Error == "" }); i >= 0 {
		since = runs[i].Started
	}

	list, err := d.store.List()
	if err != nil {
		return nil, err
	}
	// den's own jobs read skills to keep them, which is no use of them.
	runSessions, err := d.db.Sessions(d.ctx, store.Filter{Kinds: []store.Kind{store.KindJob}, Shelf: store.Everywhere})
	if err != nil {
		return nil, err
	}
	upkeep := map[string]bool{}
	for _, r := range runSessions {
		if own(jobs.Job{Name: r.Job}) {
			upkeep[r.ID] = true
		}
	}
	used, err := sessions.SkillsUsed(d.cfg.Sessions, upkeep)
	if err != nil {
		return nil, err
	}
	uses, err := skills.Uses(filepath.Join(d.cfg.Space, ".fx", "skills"), used, list, time.Now())
	if err != nil {
		return nil, err
	}

	space, err := tidy.Read(d.cfg, since, uses, list)
	if err != nil {
		return nil, err
	}
	space.Review = review
	return tidy.Findings(space), nil
}

// stopped says whether den is stopping, and so starts no new work.
func (d *daemon) stopped() bool {
	select {
	case <-d.stopping:
		return true
	default:
		return false
	}
}

// jobRuns names the sessions of job runs, archived ones too.
func (d *daemon) jobRuns(ctx context.Context) (map[string]bool, error) {
	runs, err := d.db.Sessions(ctx, store.Filter{Kinds: []store.Kind{store.KindJob}, Shelf: store.Everywhere})
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(runs))
	for _, r := range runs {
		ids[r.ID] = true
	}
	return ids, nil
}

// maxParts is how many runs the nightly review takes at most in a night.
const maxParts = 5

// reviewed is when the conversations the nightly review has read end: the
// time of its stamp in the space.
func (d *daemon) reviewed() time.Time {
	info, err := os.Stat(d.reviewStamp())
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

// review marks the conversations up to end as read by the nightly review.
func (d *daemon) review(end time.Time) {
	path := d.reviewStamp()
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		log.Printf("reflect: stamp: %v", err)
		return
	}
	if err := os.Chtimes(path, end, end); err != nil {
		log.Printf("reflect: stamp: %v", err)
	}
}

func (d *daemon) reviewStamp() string {
	return filepath.Join(d.cfg.Space, ".reflect-stamp")
}

// digest gathers the conversations the nightly review has not read, a
// part that fits the model: about a third of its context window, as a
// character is about a third of a token, and at most sessions.Budget.
func (d *daemon) digest(choice runner.Choice) (sessions.Digest, error) {
	jobRuns, err := d.jobRuns(d.ctx)
	if err != nil {
		return sessions.Digest{}, err
	}

	budget := sessions.Budget
	if w := models.Window(d.cfg, choice.Provider, choice.Model); w > 0 {
		budget = min(budget, w)
	}
	return sessions.Collect(d.cfg.Sessions, d.reviewed(), "", jobRuns, budget)
}

// unreviewed says whether conversations the nightly review has not read
// are left.
func (d *daemon) unreviewed() bool {
	jobRuns, err := d.jobRuns(d.ctx)
	if err != nil {
		log.Printf("reflect: list job runs: %v", err)
		return false
	}

	digest, err := sessions.Collect(d.cfg.Sessions, d.reviewed(), "", jobRuns, sessions.Budget)
	if err != nil {
		log.Printf("reflect: collect: %v", err)
		return false
	}
	return digest.Count > 0
}

// ListJobs serves the chat's /jobs.
func (d *daemon) ListJobs() []jobs.Job {
	list, err := d.store.List()
	if err != nil {
		log.Printf("jobs: %v", err)
	}
	return list
}

// deleteSession deletes session id from fx and from den's store, fx first,
// so a failure leaves it to delete again. On an error it returns the HTTP
// status that suits it.
func (d *daemon) deleteSession(ctx context.Context, id string) (int, error) {
	// fx saves a session with its first turn, so it may not have one den
	// named, and den may not know one fx has.
	inFX, err := d.fxSessions()
	if err != nil {
		return http.StatusInternalServerError, err
	}
	_, err = d.db.Session(ctx, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return http.StatusInternalServerError, err
	}
	return d.dropSession(ctx, id, inFX[id], err == nil)
}

// fxSessions are the sessions fx saved.
func (d *daemon) fxSessions() (map[string]bool, error) {
	list, err := sessions.List(d.cfg.Sessions, 1<<20)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(list))
	for _, s := range list {
		ids[s.ID] = true
	}
	return ids, nil
}

// dropSession is deleteSession for a session that fx and den's store have
// as inFX and inStore say.
func (d *daemon) dropSession(ctx context.Context, id string, inFX, inStore bool) (int, error) {
	if !inFX && !inStore {
		return http.StatusNotFound, fmt.Errorf("no session %s", id)
	}

	drop := func() error {
		if !inFX {
			return nil
		}
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		return runner.DeleteSession(ctx, d.cfg, id)
	}
	if err := d.chat.Forget(id, drop); err != nil {
		if errors.Is(err, chat.ErrBusy) {
			return http.StatusConflict, err
		}
		return http.StatusInternalServerError, err
	}
	d.models.ForgetSession(id)
	return http.StatusOK, nil
}

// Answer passes the user's answer from the chat to a question den asked,
// and Rules, Forget, and Actions serve the chat's /log.
func (d *daemon) Answer(id, outcome string) (string, bool) { return d.ask.Answer(id, outcome) }

func (d *daemon) Rules() []approve.Rule { return d.ask.Rules() }

func (d *daemon) Forget(id string) (approve.Rule, bool) { return d.ask.Forget(id) }

func (d *daemon) Actions(since time.Time) []approve.Action { return d.ask.Actions(since) }

// deliver sends a run's reply, or its failure, to the user. quiet says the
// run's agent had nothing to send, and note what it changed in its memory.
func (d *daemon) deliver(j jobs.Job, run jobs.Run, quiet bool, note *events.Memory) bool {
	var text string
	switch {
	case run.Error != "":
		text = fmt.Sprintf("⚠️ den job %s failed: %s", j.Title, run.Why())
	case silent(j, run, quiet):
		return false
	default:
		text = heading(j)
		if run.Model != "" {
			text += " · " + run.Model
		}
		text += "\n\n" + run.Output
	}

	result := run.Output
	if run.Error != "" {
		result = text
	}
	quiet = quietly(j, time.Now())
	// den's own jobs' results are only recorded; their failures still tell.
	muted := own(j) && run.Error == ""
	d.events.Publish(events.Event{Type: events.Result, Session: run.SessionID, Title: j.Title, Kind: string(store.KindJob), Job: j.Name, Model: run.Model, Text: result, Failed: run.Error != "", Quiet: quiet, Muted: muted, Memory: note})

	// A reply to the job's message continues its session in the chat.
	ids, err := d.send(text, quiet)
	if err != nil {
		log.Printf("job %s: deliver: %v", j.Name, err)
		return false
	}
	d.chat.Sent(ids, run.SessionID)
	return true
}

// silent says whether a run that did not fail has nothing for the user:
// its agent said so (quiet), or the job keeps its replies in its log, or the
// reply is empty.
func silent(j jobs.Job, run jobs.Run, quiet bool) bool {
	return run.Error == "" && (quiet || j.Silent || run.Output == "")
}

// heading names the job above its reply, which would otherwise read like a
// reply in the chat: its title, with den's own jobs' icons.
func heading(j jobs.Job) string {
	switch j.Name {
	case reflectJob:
		return "🌙 " + j.Title
	case tidyJob:
		return "🧹 " + j.Title
	}
	return "⏰ " + j.Title
}

// notify sends text to the user's Telegram at once, and to the app in
// session. Text from no session, or from one den does not have, has none.
func (d *daemon) notify(session, text string) error {
	if !d.chat.Known(session) {
		session = ""
	}
	d.events.Publish(events.Event{Type: events.Notice, Session: session, Text: text})

	_, err := d.send(text, false)
	return err
}

// quietly says whether a job's reply arrives without a sound: den's nightly
// jobs always, and other repeating jobs at night. A one-time reminder
// rings, since the user asked for it at that time.
func quietly(j jobs.Job, now time.Time) bool {
	switch {
	case j.Once:
		return false
	case own(j):
		return true
	}
	return now.Hour() >= 23 || now.Hour() < 8
}

// own says whether j is one of den's own jobs.
func own(j jobs.Job) bool {
	return j.Name == reflectJob || j.Name == tidyJob
}

// send is notify that returns the ids of the messages it sent, quiet ones
// without a sound.
func (d *daemon) send(text string, quiet bool) ([]int64, error) {
	// Secrets are read on each send, so they can be added after den starts.
	telegram, err := notify.Load(d.cfg)
	if err != nil {
		log.Printf("notify (not sent): %s", text)
		return nil, err
	}
	// A job den stopped still says so as den stops.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(d.ctx), 20*time.Second)
	defer cancel()
	if quiet {
		return telegram.SendQuiet(ctx, text)
	}
	return telegram.SendIDs(ctx, text)
}

// AddRequest is the body of POST /jobs.
type AddRequest struct {
	// Name is the job's slug, and Title what the user reads, in their
	// language.
	Name     string `json:"name"`
	Title    string `json:"title"`
	Schedule string `json:"schedule"`
	Prompt   string `json:"prompt"`
	// Slot is main or second, the chat's model the job runs on.
	Slot   string `json:"slot"`
	Silent bool   `json:"silent"`
}

// RememberedRequest is the body of POST /remembered: a line on what the
// agent changed in its memory, for the user to see under its reply.
type RememberedRequest struct {
	// Session is the DEN_SESSION of the agent that changed it.
	Session string `json:"session"`
	Text    string `json:"text"`
}

// ProgressRequest is the body of POST /progress: what a running command
// says about itself, shown under its step in the chat.
type ProgressRequest struct {
	// Session is the DEN_SESSION of the agent whose command it is.
	Session string `json:"session"`
	Text    string `json:"text"`

	// Run is the grant of a den map run in den's background, and the rest
	// say how far it is.
	Run    string `json:"run,omitempty"`
	Done   int    `json:"done,omitempty"`
	Total  int    `json:"total,omitempty"`
	Failed int    `json:"failed,omitempty"`
}

// MapRequest is the body of POST /map: a den map run the user allows before
// it spends their subscription.
type MapRequest struct {
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	Effort       string `json:"effort"`
	Workers      int    `json:"workers"`
	Items        int    `json:"items"`
	File         string `json:"file"`
	Instructions string `json:"instructions"`

	// Args and Dir are the command's arguments and folder, which den runs
	// again once the user allows it.
	Args []string `json:"args,omitempty"`
	Dir  string   `json:"dir,omitempty"`
	// Session is the DEN_SESSION of the agent that ran the command, which
	// den tells what came of it.
	Session string `json:"session,omitempty"`
	// Run is the grant of the run den started after the user allowed it.
	Run string `json:"run,omitempty"`
}

// MapReply answers POST /map: run now, or the user is asked and den runs
// it once they allow it.
type MapReply struct {
	Allowed bool `json:"allowed,omitempty"`
	Waiting bool `json:"waiting,omitempty"`
	// Started says den runs it in its background, and tells the agent's
	// session what came of it.
	Started bool `json:"started,omitempty"`
}

// SendRequest is the body of POST /send. The CLI reads the file as the
// agent, so den sends only what the agent can read itself.
type SendRequest struct {
	Name    string `json:"name"`
	Caption string `json:"caption"`
	// Source is the http(s) page the file came from.
	Source string `json:"source,omitempty"`
	Data   []byte `json:"data"`
	// Session is the DEN_SESSION of the agent that sent it: the file goes
	// with the reply of the turn running there, or to the session.
	Session string `json:"session,omitempty"`
	// Widget describes the file for the app to draw itself, such as a
	// chart's data; Telegram gets the file.
	Widget json.RawMessage `json:"widget,omitempty"`
}

// SendReply answers POST /send. Replaced says the file took the place of
// one of the same name that waited for the turn's reply.
type SendReply struct {
	Sent     bool `json:"sent"`
	Replaced bool `json:"replaced,omitempty"`
}

// CheckSource accepts an empty source or an http(s) link, the only kind
// the apps and Telegram open.
func CheckSource(source string) error {
	if source == "" {
		return nil
	}
	u, err := url.Parse(source)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("source %q is not an http(s) link", source)
	}
	return nil
}

func (d *daemon) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
		since, err := time.ParseDuration(r.URL.Query().Get("since"))
		if err != nil || since <= 0 {
			since = 24 * time.Hour
		}
		reply(w, http.StatusOK, d.models.Calls(time.Now().Add(-since)))
	})

	mux.HandleFunc("GET /about", func(w http.ResponseWriter, r *http.Request) {
		a, err := d.chat.About(r.Context(), r.URL.Query().Get("session"))
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		reply(w, http.StatusOK, a)
	})

	mux.HandleFunc("GET /models", func(w http.ResponseWriter, r *http.Request) {
		list, err := d.chat.Offered(r.Context())
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		reply(w, http.StatusOK, list)
	})

	mux.HandleFunc("GET /services", func(w http.ResponseWriter, r *http.Request) {
		list, err := fetch.LoadCustom(d.cfg)
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		reply(w, http.StatusOK, list)
	})

	mux.HandleFunc("GET /jobs", func(w http.ResponseWriter, r *http.Request) {
		list, err := d.store.List()
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		reply(w, http.StatusOK, list)
	})

	mux.HandleFunc("POST /jobs", func(w http.ResponseWriter, r *http.Request) {
		var req AddRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		j, err := d.store.Add(jobs.Job{
			Name:     req.Name,
			Title:    req.Title,
			Schedule: req.Schedule,
			Prompt:   req.Prompt,
			Slot:     req.Slot,
			Silent:   req.Silent,
		}, time.Now())
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		// A repeating job goes on working after the chat that added it, so
		// /log shows it.
		if !j.Once {
			d.ask.Note(fmt.Sprintf("Job %s added: %s", j.Name, j.Schedule), approve.Went)
		}
		d.chat.JobsChanged()
		reply(w, http.StatusCreated, j)
	})

	mux.HandleFunc("PATCH /jobs/{ref}", func(w http.ResponseWriter, r *http.Request) {
		var req jobs.Change
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}

		j, err := d.store.Edit(r.PathValue("ref"), req, time.Now())
		switch {
		case errors.Is(err, jobs.ErrNotFound):
			fail(w, http.StatusNotFound, err)
		case err != nil:
			fail(w, http.StatusBadRequest, err)
		default:
			if !j.Once {
				d.ask.Note(fmt.Sprintf("Job %s edited: %s", j.Name, j.Schedule), approve.Went)
			}
			d.chat.JobsChanged()
			reply(w, http.StatusOK, j)
		}
	})

	mux.HandleFunc("DELETE /jobs/{ref}", func(w http.ResponseWriter, r *http.Request) {
		j, err := d.store.Remove(r.PathValue("ref"))
		if err != nil {
			fail(w, http.StatusNotFound, err)
			return
		}
		if !j.Once {
			d.ask.Note(fmt.Sprintf("Job %s removed", j.Name), approve.Went)
		}
		d.chat.JobsChanged()
		reply(w, http.StatusOK, j)
	})

	mux.HandleFunc("POST /jobs/{ref}/run", func(w http.ResponseWriter, r *http.Request) {
		j, err := d.store.Get(r.PathValue("ref"))
		if err != nil {
			fail(w, http.StatusNotFound, err)
			return
		}
		if !d.start(j) {
			fail(w, http.StatusConflict, fmt.Errorf("job %s is already running", j.Name))
			return
		}
		reply(w, http.StatusAccepted, j)
	})

	mux.HandleFunc("GET /jobs/{ref}/runs", func(w http.ResponseWriter, r *http.Request) {
		// A removed job's runs stay under its name.
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		if n <= 0 {
			n = 5
		}
		runs, err := d.store.Runs(r.PathValue("ref"), n)
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		reply(w, http.StatusOK, runs)
	})

	// The sessions of job runs, for the nightly review to leave out; with
	// ?own, only the runs of den's own jobs, whose reads of skills are
	// upkeep, not use.
	mux.HandleFunc("GET /sessions/runs", func(w http.ResponseWriter, r *http.Request) {
		runs, err := d.db.Sessions(r.Context(), store.Filter{Kinds: []store.Kind{store.KindJob}, Shelf: store.Everywhere})
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		ids := make([]string, 0, len(runs))
		for _, run := range runs {
			if r.URL.Query().Has("own") && !own(jobs.Job{Name: run.Job}) {
				continue
			}
			ids = append(ids, run.ID)
		}
		reply(w, http.StatusOK, ids)
	})

	mux.HandleFunc("DELETE /sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if status, err := d.deleteSession(r.Context(), id); err != nil {
			fail(w, status, err)
			return
		}
		reply(w, http.StatusOK, map[string]string{"id": id})
	})

	archive := func(archived bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			err := d.chat.Archive(r.Context(), id, archived)
			switch {
			case errors.Is(err, store.ErrNotFound):
				fail(w, http.StatusNotFound, fmt.Errorf("no session %s", id))
				return
			case err != nil:
				fail(w, http.StatusInternalServerError, err)
				return
			}
			reply(w, http.StatusOK, map[string]any{"id": id, "archived": archived})
		}
	}
	mux.HandleFunc("POST /sessions/{id}/archive", archive(true))
	mux.HandleFunc("DELETE /sessions/{id}/archive", archive(false))

	mux.HandleFunc("POST /remembered", func(w http.ResponseWriter, r *http.Request) {
		var req RememberedRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if req.Session == "" {
			fail(w, http.StatusBadRequest, errors.New("no session"))
			return
		}

		if err := d.chat.Remember(req.Session, req.Text); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		reply(w, http.StatusOK, map[string]bool{"remembered": true})
	})

	mux.HandleFunc("POST /progress", func(w http.ResponseWriter, r *http.Request) {
		var req ProgressRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if req.Run != "" {
			d.runProgress(req.Run, req.Done, req.Total, req.Failed)
		} else {
			d.chat.Note(req.Session, req.Text)
		}
		reply(w, http.StatusOK, map[string]bool{"shown": true})
	})

	mux.HandleFunc("POST /map", d.serveMap)

	mux.HandleFunc("POST /send", func(w http.ResponseWriter, r *http.Request) {
		var req SendRequest
		// The data arrives base64-encoded, a third larger than the file.
		body := http.MaxBytesReader(w, r.Body, notify.MaxUpload/3*4+1<<20)
		if err := json.NewDecoder(body).Decode(&req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if err := CheckSource(req.Source); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		ctx, cancel := context.WithTimeout(d.ctx, 5*time.Minute)
		defer cancel()
		upload := chat.Upload{Upload: notify.Upload{Name: filepath.Base(req.Name), Data: req.Data, Caption: req.Caption, Source: req.Source}, Widget: req.Widget}
		replaced, err := d.chat.Send(ctx, req.Session, upload)
		if errors.Is(err, notify.ErrNotConfigured) {
			fail(w, http.StatusServiceUnavailable, err)
			return
		} else if err != nil {
			fail(w, http.StatusBadGateway, err)
			return
		}

		reply(w, http.StatusOK, SendReply{Sent: true, Replaced: replaced})
	})

	mux.HandleFunc("GET /search", func(w http.ResponseWriter, r *http.Request) {
		query := strings.TrimSpace(r.URL.Query().Get("q"))
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		if query == "" {
			fail(w, http.StatusBadRequest, errors.New("nothing to search for"))
			return
		}
		found, err := d.search.Search(r.Context(), query, min(max(n, 1), 20))
		if err != nil {
			fail(w, http.StatusBadGateway, err)
			return
		}
		reply(w, http.StatusOK, found)
	})

	mux.HandleFunc("GET /db", func(w http.ResponseWriter, r *http.Request) {
		list, err := db.Load(d.cfg)
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		reply(w, http.StatusOK, list)
	})

	mux.HandleFunc("POST /db/query", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
			SQL  string `json:"sql,omitempty"`
			// Table asks for the schema, of one table when it is not "*".
			Table string `json:"table,omitempty"`
			// Database is another database of the same server, or "".
			Database string `json:"database,omitempty"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}

		var result db.Result
		var err error
		if req.Table != "" {
			result, err = db.Schema(r.Context(), d.cfg, req.Name, req.Database, strings.TrimPrefix(req.Table, "*"))
		} else {
			result, err = db.Query(r.Context(), d.cfg, req.Name, req.Database, req.SQL)
		}
		switch {
		case errors.Is(err, db.ErrUnknown):
			fail(w, http.StatusNotFound, err)
		case errors.Is(err, db.ErrSecret):
			fail(w, http.StatusPreconditionFailed, err)
		case err != nil:
			fail(w, http.StatusBadGateway, err)
		default:
			reply(w, http.StatusOK, result)
		}
	})

	mux.HandleFunc("POST /fetch", func(w http.ResponseWriter, r *http.Request) {
		var req fetch.Request
		// The body arrives base64-encoded, a third larger.
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, fetch.MaxBody/3*4+1<<20)).Decode(&req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		resp, err := d.fetch.Do(r.Context(), req)
		switch {
		case errors.Is(err, fetch.ErrRequest):
			fail(w, http.StatusBadRequest, err)
		case errors.Is(err, fetch.ErrSecret):
			fail(w, http.StatusPreconditionFailed, err)
		case errors.Is(err, approve.ErrDenied), errors.Is(err, approve.ErrExpired):
			fail(w, http.StatusForbidden, err)
		case err != nil:
			fail(w, http.StatusBadGateway, err)
		default:
			reply(w, http.StatusOK, resp)
		}
	})

	return mux
}

// firstSentence is the opening of instructions, enough to tell what a run
// is for: its first line, up to its first sentence, at most 160 runes.
func firstSentence(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if i := strings.Index(line, ". "); i > 0 {
		line = line[:i+1]
	}
	return clipText(line, 160)
}

// clipText keeps the first n runes of text, marking a cut with an ellipsis.
func clipText(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}
	return string(runes[:n]) + "…"
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, err error) {
	reply(w, status, map[string]string{"error": err.Error()})
}

// subscriptionModel gives a subscription's provider, codex or grok, a
// model in fx's settings once its account is connected, so fx lists and
// uses it.
func subscriptionModel(ctx context.Context, cfg config.Config, m *models.Models, provider string) {
	err := m.Default(provider, func() ([]string, error) { return runner.Offered(ctx, cfg, provider) })
	if err != nil {
		log.Printf("%s: %v", provider, err)
	}
}

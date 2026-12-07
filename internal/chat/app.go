package chat

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/unsady/den/internal/events"
	"github.com/unsady/den/internal/models"
	"github.com/unsady/den/internal/notify"
	"github.com/unsady/den/internal/runner"
	"github.com/unsady/den/internal/store"
)

// What the app asks of the chat. The app and Telegram share the chat: its
// sessions, its models, and its turns. Every reply comes in the app, and in
// Telegram when its chat is in the reply's session.

// File is a file the app sends with a message.
type File struct {
	Name string `json:"name"`
	Data []byte `json:"data"`
}

// images are the kinds of picture a model sees when attached to a turn.
var pictures = []string{"image/jpeg", "image/png", "image/gif", "image/webp"}

// Post gives text and files from the app to session, the chat's when it is
// empty. In the chat's session it joins the running turn, or waits for the
// next one; in another, such as a job run's or one the chat has left, it
// waits for a turn of its own, as a reply to a job's message does. A /bg
// task starts in the background. Files are saved in the inbox as Telegram's are, and pictures are
// attached to the turn.
func (c *Chat) Post(ctx context.Context, text, session string, files []File) error {
	// A /bg task runs in a session of its own, as it does from Telegram.
	if task, ok := bgTask(text); ok && len(files) == 0 {
		c.runBackground(ctx, nil, task)
		return nil
	}
	return c.post(ctx, text, session, files, "")
}

// Start gives text and files from the app to a new session of their own,
// which waits for a turn as any other, and returns the session's ID. A /bg
// task there is only text.
func (c *Chat) Start(ctx context.Context, text string, files []File) (string, error) {
	session := newSession()
	if err := c.store.AddSession(context.Background(), store.Session{ID: session, Kind: store.KindChat}); err != nil {
		return "", err
	}

	return session, c.post(ctx, text, session, files, "")
}

// captured is what den tells the agent of a message sent with quick capture.
const captured = "[den: the user sent this with quick capture. If it asks for something, do it; if not, put it where it belongs, such as in a note, a to-do for today, or a reminder, and reply in one line with where.]"

// Capture gives text and files the user sent with quick capture, from the
// share sheet or a hotkey, to a new session of their own, where the agent
// puts them away, and returns the session's ID.
func (c *Chat) Capture(ctx context.Context, text string, files []File) (string, error) {
	session := newSession()
	if err := c.store.AddSession(context.Background(), store.Session{ID: session, Kind: store.KindChat}); err != nil {
		return "", err
	}

	return session, c.post(ctx, text, session, files, captured)
}

// post gives text and files to session, the chat's when it is empty, with
// den's note for the agent before them, when there is one.
func (c *Chat) post(ctx context.Context, text, session string, files []File, note string) error {
	entries := []entry{{text: text}}
	if len(files) > 0 {
		entries = nil
		stamp := time.Now().UnixMilli()
		for i, f := range files {
			path, err := c.writeFile(ctx, fmt.Sprintf("%d-%d-%s", stamp, i, fileName(&notify.File{Name: f.Name})), f.Data)
			if err != nil {
				return err
			}

			file := &Upload{Upload: notify.Upload{Name: f.Name, Data: f.Data}}
			e := entry{text: "[The user sent a file, saved at " + path + "]", file: file}
			if slices.Contains(pictures, http.DetectContentType(f.Data)) {
				e = entry{text: "[The user sent a picture, attached and saved at " + path + "]", image: path, file: file}
			}
			entries = append(entries, e)
		}
		// The user's words come first and den's notes about the files after
		// them.
		if caption := strings.TrimSpace(text); caption != "" {
			entries[0].text = caption + "\n" + entries[0].text
			entries[0].shown = caption
		}
	}
	if note != "" {
		if entries[0].shown == "" && entries[0].file == nil {
			entries[0].shown = entries[0].text
		}
		entries[0].text = note + "\n" + entries[0].text
	}

	if session == "" {
		var err error
		if session, err = c.joined(appClient); err != nil {
			return err
		}
	}
	for i := range entries {
		entries[i].session = session
	}

	c.published(entries)
	c.wroteOn(entries)
	if c.steer(ctx, entries) {
		return nil
	}
	return c.enqueue(entries...)
}

// published tells the app of the user's message in entries, as the user
// wrote it: one message, though den gives the agent each file apart, with
// the files kept for the app. A file den could not keep shows as its name.
func (c *Chat) published(entries []entry) {
	var lines []string
	var files []events.Attachment
	session := ""
	for _, e := range entries {
		if e.report || e.text == "" {
			continue
		}
		session = e.session

		text := e.text
		if e.shown != "" || e.file != nil {
			text = e.shown
		}
		if text != "" {
			lines = append(lines, text)
		}
		if e.file == nil {
			continue
		}
		if kept := c.keep(session, []Upload{*e.file}); len(kept) > 0 {
			files = append(files, kept...)
		} else {
			lines = append(lines, "📎 "+e.file.Name)
		}
	}
	if len(lines) == 0 && len(files) == 0 {
		return
	}

	// A message for a session is its use: it leaves the archive now, so it
	// is not archived again before its turn.
	if err := c.touch(context.Background(), session); err != nil {
		log.Printf("chat: touch %s: %v", session, err)
	}
	c.Events.Publish(events.Event{Type: events.Message, Session: session, Text: strings.Join(lines, "\n"), Files: files})
}

// Stop stops what runs, as /stop does, and reports whether anything did.
func (c *Chat) Stop(ctx context.Context) bool {
	stopped, notices := c.halt()
	c.tell(ctx, nil, notices)
	return stopped
}

// Open makes the app go on in session, or start a new one with its next
// message when session is empty.
func (c *Chat) Open(ctx context.Context, session string) error {
	if session != "" {
		if _, err := c.store.Session(ctx, session); err != nil {
			return fmt.Errorf("no session %s", session)
		}
	}
	if err := c.enter(appClient, session); err != nil {
		return err
	}
	c.Events.Publish(events.Event{Type: events.Settings, Session: session})
	return nil
}

// Model is a model with what the app shows of it.
type Model struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// Name is the catalog's name for it, such as "GPT-5.6 Terra", or the
	// model's ID when the catalog has none.
	Name   string `json:"name"`
	Effort string `json:"effort,omitempty"`
	// Efforts are its levels, none when it has no choice.
	Efforts []string `json:"efforts,omitempty"`
	// Window is its context window in tokens, 0 when unknown.
	Window int `json:"window,omitempty"`
}

// Setup is what the app shows of the chat.
type Setup struct {
	Session string `json:"session,omitempty"`
	// Running holds the latest step of each session whose turn runs, empty
	// until its first.
	Running map[string]string `json:"running"`
	Model   Model             `json:"model"`
	// Second is the model the jobs set to it run on, nil without one.
	Second *Model `json:"second,omitempty"`
	// Recent are the models chosen last, newest first.
	Recent    []Model  `json:"recent"`
	Providers []string `json:"providers"`
	// Jobs holds each job's title by its name, which a job run's session
	// carries; a job's runs go under it.
	Jobs map[string]string `json:"jobs"`
}

// Setup reads the chat's session, its models, and whether a turn runs.
func (c *Chat) Setup(ctx context.Context) (Setup, error) {
	setup, provider, model, err := c.current(ctx)
	if err != nil {
		return Setup{}, err
	}

	c.mu.Lock()
	s := Setup{Session: c.cursor(appClient), Running: maps.Clone(c.steps), Providers: setup.Providers}
	effort, second, recent := c.mainModel().Effort, c.second(), c.recent()
	c.mu.Unlock()

	s.Model = c.describe(provider, model, effort)
	if second != nil {
		m := c.describe(second.Provider, second.Model, second.Effort)
		s.Second = &m
	}
	for _, ref := range recent {
		p, m, _ := strings.Cut(ref, "/")
		s.Recent = append(s.Recent, c.describe(p, m, ""))
	}

	list, err := c.store.Jobs(ctx)
	if err != nil {
		return Setup{}, err
	}
	s.Jobs = make(map[string]string, len(list))
	for _, j := range list {
		s.Jobs[j.Name] = j.Title
	}
	return s, nil
}

// JobsChanged tells the app a job was added, edited, removed, or ran.
func (c *Chat) JobsChanged() {
	c.changed(nil)
}

// Models lists provider's models, the provider fx uses when it is empty.
func (c *Chat) Models(ctx context.Context, provider string) ([]Model, error) {
	if provider == "" {
		setup, err := runner.Status(ctx, c.cfg, "")
		if err != nil {
			return nil, err
		}
		provider = setup.Provider
	}
	ids, err := runner.Models(ctx, c.cfg, provider)
	if err != nil {
		return nil, err
	}
	list := make([]Model, 0, len(ids))
	for _, id := range ids {
		list = append(list, c.describe(provider, id, ""))
	}
	return list, nil
}

// About is what den about tells the agent of the models it can use.
type About struct {
	// Kind is the asking session's kind, chat, bg, or job, and Model the
	// model it runs on; both are empty when den does not know the session.
	Kind  string `json:"kind,omitempty"`
	Model *Model `json:"model,omitempty"`
	Main  Model  `json:"main"`
	// Second is the model of the jobs set to it, nil without one.
	Second    *Model   `json:"second,omitempty"`
	Providers []string `json:"providers"`
	// Decision are the decision models den map can ask, as provider/model.
	Decision []string `json:"decision,omitempty"`
}

// About reads the chat's models and the one session runs on.
func (c *Chat) About(ctx context.Context, session string) (About, error) {
	setup, provider, model, err := c.current(ctx)
	if err != nil {
		return About{}, err
	}

	c.mu.Lock()
	main, second := c.mainModel(), c.second()
	c.mu.Unlock()

	a := About{Main: c.describe(provider, model, main.Effort), Providers: setup.Providers, Decision: models.Decision(c.cfg)}
	if second != nil {
		m := c.describe(second.Provider, second.Model, second.Effort)
		a.Second = &m
	}

	// The model the session's turns run on, by the rule they use.
	if s, err := c.store.Session(ctx, session); err == nil {
		choice, err := c.choiceOf(session)
		if err != nil {
			return About{}, err
		}
		m := a.Main
		if choice != main {
			m = c.describe(cmp.Or(choice.Provider, provider), choice.Model, choice.Effort)
			if choice.Provider == "" && choice.Model == "" {
				m = c.describe(provider, model, choice.Effort)
			}
		}
		a.Kind, a.Model = string(s.Kind), &m
	}
	return a, nil
}

// Offered lists the models of every provider fx is set up for, asking
// fx about them at once. A provider fx cannot list is left out.
func (c *Chat) Offered(ctx context.Context) ([]Model, error) {
	setup, err := runner.Status(ctx, c.cfg, "")
	if err != nil {
		return nil, err
	}

	lists := make([][]Model, len(setup.Providers))
	var wg sync.WaitGroup
	for i, provider := range setup.Providers {
		wg.Go(func() {
			ids, err := runner.Offered(ctx, c.cfg, provider)
			if err != nil {
				log.Printf("chat: models of %s: %v", provider, err)
				return
			}
			for _, id := range ids {
				lists[i] = append(lists[i], c.describe(provider, id, ""))
			}
		})
	}
	wg.Wait()
	return slices.Concat(lists...), nil
}

// ChooseModel, ChooseEffort, ChooseSecond, and ChooseSecondEffort change
// what /model and /effort change.
func (c *Chat) ChooseModel(ctx context.Context, provider, model string) error {
	_, err := c.chooseModel(ctx, provider, model)
	return c.changed(err)
}

func (c *Chat) ChooseEffort(ctx context.Context, level string) error {
	_, err := c.chooseEffort(ctx, cmpDefault(level))
	return c.changed(err)
}

// ChooseSecond removes the second model when model is empty.
func (c *Chat) ChooseSecond(ctx context.Context, provider, model string) error {
	_, _, err := c.chooseSecond(ctx, provider, model)
	return c.changed(err)
}

func (c *Chat) ChooseSecondEffort(ctx context.Context, level string) error {
	_, err := c.chooseSecondEffort(ctx, cmpDefault(level))
	return c.changed(err)
}

// changed tells the app the settings changed, unless err says they did not.
func (c *Chat) changed(err error) error {
	if err == nil {
		c.Events.Publish(events.Event{Type: events.Settings, Session: c.cursor(appClient)})
	}
	return err
}

// cmpDefault names the model's own level as /effort does.
func cmpDefault(level string) string {
	if level == "" {
		return "default"
	}
	return level
}

// describe names a model as the app shows it.
func (c *Chat) describe(provider, model, effort string) Model {
	name := c.catalogName(provider, model)
	if name == "" {
		name = model
	}
	return Model{Provider: provider, Model: model, Name: name, Effort: effort, Efforts: c.efforts(provider, model), Window: c.window(provider, model)}
}

// catalogName reads the model's name from fx's catalog of the provider, or
// "" when it has none.
func (c *Chat) catalogName(provider, model string) string {
	home := filepath.Dir(filepath.Dir(c.cfg.Sessions))
	data, err := os.ReadFile(filepath.Join(home, "model-catalogs", provider+".json"))
	if err != nil {
		return ""
	}
	var catalog map[string]struct {
		Name string `json:"name"`
	}
	json.Unmarshal(data, &catalog)
	return catalog[model].Name
}

// Job is a job as the app's jobs page shows it.
type Job struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	// Model names the model the job runs on.
	Model string    `json:"model"`
	Next  time.Time `json:"next"`
	// Failed marks a job whose last run failed, and Error says why.
	Failed bool   `json:"failed,omitempty"`
	Error  string `json:"error,omitempty"`
}

// Jobs lists the jobs, those whose last run failed first, then by their
// next run.
func (c *Chat) Jobs(ctx context.Context) ([]Job, error) {
	list, err := c.store.Jobs(ctx)
	if err != nil {
		return nil, err
	}

	// A slot's model is read once: fx's own choice asks fx for its name.
	models := map[string]string{}
	out := make([]Job, 0, len(list))
	for _, j := range list {
		model, ok := models[j.Slot]
		if !ok {
			choice := c.Choice(ctx, j.Slot)
			model = c.describe(choice.Provider, choice.Model, "").Name
			models[j.Slot] = model
		}

		job := Job{Name: j.Name, Title: j.Title, Model: model, Next: j.NextRun, Failed: j.LastStatus == "failed"}
		if job.Failed {
			runs, err := c.store.Runs(ctx, j.Name, 1)
			if err != nil {
				return nil, err
			}
			if len(runs) > 0 {
				job.Error = runs[0].Why()
			}
		}
		out = append(out, job)
	}

	// The store lists them by their next run already.
	slices.SortStableFunc(out, func(a, b Job) int {
		switch {
		case a.Failed == b.Failed:
			return 0
		case a.Failed:
			return -1
		}
		return 1
	})
	return out, nil
}

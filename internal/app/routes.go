package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/unsady/den/internal/api"
	"github.com/unsady/den/internal/approve"
	"github.com/unsady/den/internal/chat"
	"github.com/unsady/den/internal/events"
	"github.com/unsady/den/internal/memory"
	"github.com/unsady/den/internal/push"
	"github.com/unsady/den/internal/store"
	"github.com/unsady/den/internal/today"
	"github.com/unsady/den/internal/transcribe"
)

// answers are the app's names for the answers to a question.
var answers = map[string]string{
	"allow":  approve.Allowed,
	"deny":   approve.Denied,
	"always": approve.Always,
	"hour":   approve.ForHour,
}

// Handler serves the app's API to apps that paired.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, f api.Func) { mux.Handle(pattern, f) }

	handle("GET /events", s.stream)
	handle("GET /setup", s.setup)
	handle("GET /results", s.listResults)

	handle("GET /models", s.listModels)
	handle("PUT /model", s.choose(func(ctx context.Context, c choice) error {
		return s.chat.ChooseModel(ctx, c.Provider, c.Model)
	}))
	handle("PUT /effort", s.choose(func(ctx context.Context, c choice) error {
		return s.chat.ChooseEffort(ctx, c.Effort)
	}))
	handle("PUT /second", s.choose(func(ctx context.Context, c choice) error {
		return s.chat.ChooseSecond(ctx, c.Provider, c.Model)
	}))
	handle("PUT /second/effort", s.choose(func(ctx context.Context, c choice) error {
		return s.chat.ChooseSecondEffort(ctx, c.Effort)
	}))

	handle("GET /sessions", s.listSessions)
	handle("GET /sessions/{id}", s.sessionMessages)
	handle("GET /sessions/{id}/files/{file}", s.sessionFile)
	handle("GET /search", s.search)
	handle("DELETE /sessions/{id}", s.deleteSession)
	handle("POST /sessions/{id}/archive", s.archive(true))
	handle("DELETE /sessions/{id}/archive", s.archive(false))
	handle("POST /sessions/{id}/open", s.openSession)
	handle("POST /sessions/{id}/retry", s.retry)
	handle("POST /sessions/{id}/continue", s.continueSession)
	handle("POST /sessions/{id}/compact", s.compact)
	handle("POST /new", s.newSession)
	handle("POST /messages", s.sendMessage)
	handle("POST /stop", s.stop)
	handle("POST /runs/{id}/stop", s.runStop)
	handle("POST /transcribe", s.transcribe)
	handle("POST /dictations", s.startDictation)
	handle("POST /dictations/{id}/audio", s.addDictation)
	handle("POST /dictations/{id}/end", s.endDictation)
	handle("DELETE /dictations/{id}", s.cancelDictation)

	handle("GET /jobs", s.listJobs)
	handle("GET /memory", s.readMemory)
	handle("PUT /memory", s.writeMemory)
	handle("GET /today", s.readToday)
	handle("PUT /today/tasks/{index}", s.checkTask)

	handle("POST /devices", s.addDevice)
	handle("GET /questions", s.listQuestions)
	handle("POST /questions/{id}", s.answer)
	handle("GET /rules", s.listRules)
	handle("DELETE /rules/{id}", s.forgetRule)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.allowed(r) {
			api.Fail(w, api.Errorf(http.StatusUnauthorized, "pair the app with den app pair"))
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// choose serves a request that changes a model or an effort by how, and
// answers with the setup.
func (s *Server) choose(how func(ctx context.Context, req choice) error) api.Func {
	return func(w http.ResponseWriter, r *http.Request) error {
		var req choice
		if err := api.Decode(w, r, &req, 0); err != nil {
			return err
		}
		if err := how(r.Context(), req); err != nil {
			return api.Status(http.StatusBadRequest, err)
		}
		return s.setup(w, r)
	}
}

// archive serves a request that moves a session to the archive, or back
// when archived is false.
func (s *Server) archive(archived bool) api.Func {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		err := s.chat.Archive(r.Context(), id, archived)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return api.Errorf(http.StatusNotFound, "no session %s", id)
		case err != nil:
			return err
		}
		return api.JSON(w, http.StatusOK, map[string]any{"id": id, "archived": archived})
	}
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) error {
	list, err := s.chat.Models(r.Context(), r.URL.Query().Get("provider"))
	if err != nil {
		return api.Status(http.StatusBadRequest, err)
	}
	return api.JSON(w, http.StatusOK, list)
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) error {
	// ?job= keeps the runs of one job, older ones too. With ?limit= the
	// list comes in pages, each with where the next starts, which
	// ?before= takes.
	query := r.URL.Query()
	limit, paged, err := pageLimit(query.Get("limit"))
	if err != nil {
		return api.Status(http.StatusBadRequest, err)
	}
	before, err := sessionMark(query.Get("before"))
	if err != nil {
		return api.Status(http.StatusBadRequest, err)
	}

	// ?archived=1 lists the archive instead of the feed.
	shelf := store.Feed
	if query.Get("archived") == "1" {
		shelf = store.Archive
	}
	list, err := s.chat.Sessions(r.Context(), shelf, query.Get("job"), before, limit)
	if err != nil {
		return err
	}
	out := make([]session, 0, len(list))
	for _, l := range list {
		out = append(out, session{ID: l.ID, Kind: string(l.Kind), Parent: l.Parent, Job: l.Job, Title: l.Title, Archived: l.Archived, Updated: l.Updated, Context: l.Context})
	}
	if !paged {
		return api.JSON(w, http.StatusOK, out)
	}

	page := sessionPage{Sessions: out}
	if len(list) == limit {
		last := list[len(list)-1]
		page.Before = fmt.Sprintf("%d:%s", last.Updated.UnixMilli(), last.ID)
	}
	return api.JSON(w, http.StatusOK, page)
}

func (s *Server) sessionMessages(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if strings.ContainsAny(id, `/\`) || id == "." || id == ".." {
		return api.Errorf(http.StatusBadRequest, "bad session id")
	}
	// A session from before the journal has nothing to show.
	journal, err := events.Journal(s.events.Dir, id)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// With ?limit= the messages come in pages, the latest first, each
	// with where the one before it ends, which ?before= takes.
	query := r.URL.Query()
	limit, paged, err := pageLimit(query.Get("limit"))
	if err != nil {
		return api.Status(http.StatusBadRequest, err)
	}

	end := len(journal)
	if b := query.Get("before"); b != "" {
		n, err := strconv.Atoi(b)
		if err != nil || n < 0 {
			return api.Errorf(http.StatusBadRequest, "bad before")
		}
		end = min(n, end)
	}

	start := 0
	if paged {
		start = max(0, end-limit)
	}

	list := []message{}
	for _, e := range journal[start:end] {
		m := message{Key: e.Key, Mine: e.Type == events.Message, Text: e.Text, At: e.At, Failed: e.Failed, Retry: e.Retry, Files: e.Files, Memory: e.Memory}
		if e.Type == events.Compacted {
			m.Compacted = &compaction{Before: e.Before, After: e.Context}
		}
		list = append(list, m)
	}
	// The journal keeps an offer to retry for good: once its messages
	// went again, or the user wrote on, den holds nothing to retry.
	if n := len(list); n > 0 && end == len(journal) && list[n-1].Retry == events.RetryAgain && !s.chat.Holds(r.Context(), id) {
		list[n-1].Retry = ""
	}
	if !paged {
		return api.JSON(w, http.StatusOK, list)
	}

	page := messagePage{Messages: list}
	if start > 0 {
		page.Before = strconv.Itoa(start)
	}
	return api.JSON(w, http.StatusOK, page)
}

// search finds, by ?q=, the messages of every session, archived ones too,
// that hold each of its words, the latest first, each with its session.
func (s *Server) search(w http.ResponseWriter, r *http.Request) error {
	query := r.URL.Query()
	limit, _, err := pageLimit(query.Get("limit"))
	if err != nil {
		return api.Status(http.StatusBadRequest, err)
	}
	if limit <= 0 {
		limit = 50
	}
	all, err := s.chat.Sessions(r.Context(), store.Everywhere, "", nil, 1<<20)
	if err != nil {
		return err
	}
	sessions := make(map[string]store.Session, len(all))
	for _, l := range all {
		sessions[l.ID] = l
	}

	// A journal den keeps no session for is one it is deleting.
	kept := func(id string) bool { _, ok := sessions[id]; return ok }
	found, err := events.Search(r.Context(), s.events.Dir, query.Get("q"), limit, kept)
	if err != nil {
		return err
	}

	results := []hit{}
	for _, e := range found {
		l := sessions[e.Session]
		results = append(results, hit{
			Session: session{ID: l.ID, Kind: string(l.Kind), Parent: l.Parent, Job: l.Job, Title: l.Title, Archived: l.Archived, Updated: l.Updated},
			Message: message{Key: e.Key, Mine: e.Type == events.Message, Text: e.Text, At: e.At, Failed: e.Failed, Files: e.Files, Memory: e.Memory},
		})
	}
	return api.JSON(w, http.StatusOK, map[string]any{"results": results})
}

func (s *Server) sessionFile(w http.ResponseWriter, r *http.Request) error {
	id, file := r.PathValue("id"), r.PathValue("file")
	if strings.ContainsAny(id+file, `/\`) || id == ".." || file == ".." {
		return api.Errorf(http.StatusBadRequest, "bad file name")
	}
	http.ServeFile(w, r, s.events.FilePath(id, file))
	return nil
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	// An app that takes the user's one message back after Stop deletes the
	// session only if nothing was said there since.
	if r.URL.Query().Has("untouched") {
		if !s.chat.OneMessage(id) {
			return api.Errorf(http.StatusConflict, "the session holds more than one message")
		}
	} else if s.chat.StopSession(r.Context(), id) {
		// The user confirmed the delete, so a turn that runs there stops
		// first rather than keeping the session.
		settle, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		err := s.chat.Settle(settle, id)
		cancel()
		if err != nil {
			return api.Errorf(http.StatusConflict, "the turn in this session has not stopped yet")
		}
	}
	if err := s.drop(r.Context(), id); err != nil {
		return err
	}

	// A client that was in the session is in none now, so the apps
	// read the setup again.
	s.events.Publish(events.Event{Type: events.Settings})
	return api.JSON(w, http.StatusOK, map[string]string{"id": id})
}

func (s *Server) openSession(w http.ResponseWriter, r *http.Request) error {
	if err := s.chat.Open(r.Context(), r.PathValue("id")); err != nil {
		return api.Status(http.StatusNotFound, err)
	}
	return s.setup(w, r)
}

func (s *Server) newSession(w http.ResponseWriter, r *http.Request) error {
	if err := s.chat.Open(r.Context(), ""); err != nil {
		return err
	}
	return s.setup(w, r)
}

func (s *Server) sendMessage(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Text string `json:"text"`
		// Session is where it goes when it is not the chat's own, such
		// as a job run's.
		Session string `json:"session"`
		// New starts a session of its own for it, whose ID the answer
		// gives.
		New bool `json:"new"`
		// Capture marks what the user sent with quick capture, for the
		// agent to put away; it starts a session of its own as New does.
		Capture bool `json:"capture"`
		// Files are what the user attached, in base64.
		Files []chat.File `json:"files"`
	}
	if err := api.Decode(w, r, &req, maxMessage); err != nil {
		return err
	}
	if strings.TrimSpace(req.Text) == "" && len(req.Files) == 0 {
		return api.Errorf(http.StatusBadRequest, "nothing to send")
	}
	if (req.New || req.Capture) && req.Session != "" {
		return api.Errorf(http.StatusBadRequest, "a new message goes to no session")
	}

	// The turn outlives the request; its reply comes as an event.
	if req.New || req.Capture {
		start := s.chat.Start
		if req.Capture {
			start = s.chat.Capture
		}
		session, err := start(context.WithoutCancel(r.Context()), req.Text, req.Files)
		if err != nil {
			return err
		}
		return api.JSON(w, http.StatusOK, map[string]any{"sent": true, "session": session})
	}
	if err := s.chat.Post(context.WithoutCancel(r.Context()), req.Text, req.Session, req.Files); err != nil {
		return err
	}
	return api.JSON(w, http.StatusOK, map[string]bool{"sent": true})
}

// transcribe turns the audio in the body into text for the user to send.
func (s *Server) transcribe(w http.ResponseWriter, r *http.Request) error {
	audio, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDictation))
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return api.Status(http.StatusRequestEntityTooLarge, err)
	}
	if err != nil {
		return api.Status(http.StatusBadRequest, err)
	}
	if len(audio) == 0 {
		return api.Errorf(http.StatusBadRequest, "no audio")
	}

	text, err := transcribe.Text(r.Context(), s.cfg, "dictation.wav", audio)
	if errors.Is(err, transcribe.ErrNotConfigured) {
		return api.Status(http.StatusConflict, err)
	}
	if err != nil {
		return err
	}
	return api.JSON(w, http.StatusOK, map[string]string{"text": text})
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) error {
	list, err := s.chat.Jobs(r.Context())
	if err != nil {
		return err
	}
	return api.JSON(w, http.StatusOK, list)
}

func (s *Server) readMemory(w http.ResponseWriter, r *http.Request) error {
	m, err := memory.Read(s.cfg)
	if err != nil {
		return err
	}
	return api.JSON(w, http.StatusOK, m)
}

func (s *Server) writeMemory(w http.ResponseWriter, r *http.Request) error {
	var m memory.Memory
	if err := api.Decode(w, r, &m, 0); err != nil {
		return err
	}
	err := memory.Write(s.cfg, m)
	switch {
	case errors.Is(err, memory.ErrChanged):
		return api.Status(http.StatusConflict, err)
	case err != nil:
		return err
	}

	m, err = memory.Read(s.cfg)
	if err != nil {
		return err
	}
	return api.JSON(w, http.StatusOK, m)
}

func (s *Server) readToday(w http.ResponseWriter, r *http.Request) error {
	tasks, err := today.Tasks(s.cfg)
	if err != nil {
		return err
	}
	return api.JSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

// checkTask ticks the to-do at its index in the list, or unticks it, while it
// still reads the text the app showed.
func (s *Server) checkTask(w http.ResponseWriter, r *http.Request) error {
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 {
		return api.Errorf(http.StatusBadRequest, "no to-do %q", r.PathValue("index"))
	}
	var req struct {
		Text string `json:"text"`
		Done bool   `json:"done"`
	}
	if err := api.Decode(w, r, &req, 0); err != nil {
		return err
	}

	err = today.Check(s.cfg, index, req.Text, req.Done)
	switch {
	case errors.Is(err, today.ErrChanged):
		return api.Status(http.StatusConflict, err)
	case err != nil:
		return err
	}

	tasks, err := today.Tasks(s.cfg)
	if err != nil {
		return err
	}
	return api.JSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

func (s *Server) stop(w http.ResponseWriter, r *http.Request) error {
	// With a session, only its turn stops; without, everything does.
	var req struct {
		Session string `json:"session"`
	}
	if err := api.Decode(w, r, &req, 0); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if req.Session != "" {
		stopped, untouched := s.chat.Interrupt(r.Context(), req.Session)
		return api.JSON(w, http.StatusOK, map[string]bool{"stopped": stopped, "untouched": untouched})
	}
	return api.JSON(w, http.StatusOK, map[string]bool{"stopped": s.chat.Stop(r.Context())})
}

// runStop stops a run in the background, whose session then hears that the user did.
func (s *Server) runStop(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if err := s.stopRun(id); err != nil {
		return err
	}
	return api.JSON(w, http.StatusOK, map[string]string{"id": id})
}

func (s *Server) retry(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	err := s.chat.Retry(r.Context(), id)
	switch {
	case errors.Is(err, chat.ErrNothingHeld):
		return api.Status(http.StatusConflict, err)
	case err != nil:
		return err
	}
	return api.JSON(w, http.StatusOK, map[string]string{"id": id})
}

func (s *Server) continueSession(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	err := s.chat.Continue(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return api.Errorf(http.StatusNotFound, "no session %s", id)
	case err != nil:
		return err
	}
	return api.JSON(w, http.StatusOK, map[string]string{"id": id})
}

// compact starts compacting a session. It runs on after the answer; the
// session's events say how it went.
func (s *Server) compact(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	err := s.chat.Compact(r.Context(), id)
	switch {
	case errors.Is(err, chat.ErrUnknown):
		return api.Errorf(http.StatusNotFound, "no session %s", id)
	case errors.Is(err, chat.ErrBusy):
		return api.Status(http.StatusConflict, err)
	case err != nil:
		return err
	}
	w.WriteHeader(http.StatusAccepted)
	return nil
}

// addDevice keeps a phone's token for pushes, which it gives each time it
// starts.
func (s *Server) addDevice(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Token string `json:"token"`
	}
	if err := api.Decode(w, r, &req, 0); err != nil {
		return err
	}
	if err := push.Add(s.cfg, req.Token); err != nil {
		return api.Status(http.StatusBadRequest, err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) listQuestions(w http.ResponseWriter, r *http.Request) error {
	return api.JSON(w, http.StatusOK, s.ask.Pending())
}

func (s *Server) answer(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Answer string `json:"answer"`
	}
	if err := api.Decode(w, r, &req, 0); err != nil {
		return err
	}
	outcome, ok := answers[req.Answer]
	if !ok {
		return api.Errorf(http.StatusBadRequest, "the answer is allow, deny, always, or hour, not %q", req.Answer)
	}
	text, found := s.ask.Answer(r.PathValue("id"), outcome)
	if !found {
		return api.Errorf(http.StatusGone, "this question no longer waits")
	}
	return api.JSON(w, http.StatusOK, map[string]string{"text": text})
}

// listRules lists the kinds of action the user allowed for good, oldest
// first, then those allowed for an hour, with when each ends; deleting one
// has den ask about that kind again.
func (s *Server) listRules(w http.ResponseWriter, r *http.Request) error {
	type rule struct {
		ID     string     `json:"id"`
		Label  string     `json:"label"`
		Source string     `json:"source,omitempty"`
		Added  time.Time  `json:"added"`
		Until  *time.Time `json:"until,omitempty"`
	}
	list := []rule{}
	for _, r := range append(s.ask.Rules(), s.ask.Hours()...) {
		var until *time.Time
		if !r.Until.IsZero() {
			until = &r.Until
		}
		list = append(list, rule{ID: r.ID(), Label: r.Label, Source: r.Source, Added: r.Added, Until: until})
	}
	return api.JSON(w, http.StatusOK, list)
}

func (s *Server) forgetRule(w http.ResponseWriter, r *http.Request) error {
	if _, found := s.ask.Forget(r.PathValue("id")); !found {
		return api.Errorf(http.StatusNotFound, "that rule is already gone")
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) listResults(w http.ResponseWriter, r *http.Request) error {
	s.mu.Lock()
	list := append([]events.Event{}, s.results...)
	s.mu.Unlock()
	return api.JSON(w, http.StatusOK, list)
}

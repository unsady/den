package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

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

	mux.HandleFunc("GET /events", s.stream)
	mux.HandleFunc("GET /setup", s.setup)
	mux.HandleFunc("GET /results", s.listResults)

	mux.HandleFunc("GET /models", s.listModels)
	mux.HandleFunc("PUT /model", s.choose(func(ctx context.Context, c choice) error {
		return s.chat.ChooseModel(ctx, c.Provider, c.Model)
	}))
	mux.HandleFunc("PUT /effort", s.choose(func(ctx context.Context, c choice) error {
		return s.chat.ChooseEffort(ctx, c.Effort)
	}))
	mux.HandleFunc("PUT /second", s.choose(func(ctx context.Context, c choice) error {
		return s.chat.ChooseSecond(ctx, c.Provider, c.Model)
	}))
	mux.HandleFunc("PUT /second/effort", s.choose(func(ctx context.Context, c choice) error {
		return s.chat.ChooseSecondEffort(ctx, c.Effort)
	}))

	mux.HandleFunc("GET /sessions", s.listSessions)
	mux.HandleFunc("GET /sessions/{id}", s.sessionMessages)
	mux.HandleFunc("GET /sessions/{id}/files/{file}", s.sessionFile)
	mux.HandleFunc("GET /search", s.search)
	mux.HandleFunc("DELETE /sessions/{id}", s.deleteSession)
	mux.HandleFunc("POST /sessions/{id}/archive", s.archive(true))
	mux.HandleFunc("DELETE /sessions/{id}/archive", s.archive(false))
	mux.HandleFunc("POST /sessions/{id}/open", s.openSession)
	mux.HandleFunc("POST /sessions/{id}/retry", s.retry)
	mux.HandleFunc("POST /sessions/{id}/continue", s.continueSession)
	mux.HandleFunc("POST /sessions/{id}/compact", s.compact)
	mux.HandleFunc("POST /new", s.newSession)
	mux.HandleFunc("POST /messages", s.sendMessage)
	mux.HandleFunc("POST /stop", s.stop)
	mux.HandleFunc("POST /transcribe", s.transcribe)

	mux.HandleFunc("GET /jobs", s.listJobs)
	mux.HandleFunc("GET /memory", s.readMemory)
	mux.HandleFunc("PUT /memory", s.writeMemory)
	mux.HandleFunc("GET /today", s.readToday)
	mux.HandleFunc("PUT /today/tasks/{index}", s.checkTask)

	mux.HandleFunc("POST /devices", s.addDevice)
	mux.HandleFunc("GET /questions", s.listQuestions)
	mux.HandleFunc("POST /questions/{id}", s.answer)
	mux.HandleFunc("GET /rules", s.listRules)
	mux.HandleFunc("DELETE /rules/{id}", s.forgetRule)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.allowed(r) {
			fail(w, http.StatusUnauthorized, errors.New("pair the app with den app pair"))
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// choose serves a request that changes a model or an effort by how, and
// answers with the setup.
func (s *Server) choose(how func(ctx context.Context, req choice) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req choice
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if err := how(r.Context(), req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		s.setup(w, r)
	}
}

// archive serves a request that moves a session to the archive, or back
// when archived is false.
func (s *Server) archive(archived bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		err := s.chat.Archive(r.Context(), id, archived)
		switch {
		case errors.Is(err, store.ErrNotFound):
			fail(w, http.StatusNotFound, fmt.Errorf("no session %s", id))
			return
		case err != nil:
			fail(w, http.StatusInternalServerError, err)
			return
		}
		reply(w, map[string]any{"id": id, "archived": archived})
	}
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	list, err := s.chat.Models(r.Context(), r.URL.Query().Get("provider"))
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	reply(w, list)
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	// ?job= keeps the runs of one job, older ones too. With ?limit= the
	// list comes in pages, each with where the next starts, which
	// ?before= takes.
	query := r.URL.Query()
	limit, paged, err := pageLimit(query.Get("limit"))
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	before, err := sessionMark(query.Get("before"))
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}

	// ?archived=1 lists the archive instead of the feed.
	shelf := store.Feed
	if query.Get("archived") == "1" {
		shelf = store.Archive
	}
	list, err := s.chat.Sessions(r.Context(), shelf, query.Get("job"), before, limit)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]session, 0, len(list))
	for _, l := range list {
		out = append(out, session{ID: l.ID, Kind: string(l.Kind), Parent: l.Parent, Job: l.Job, Title: l.Title, Archived: l.Archived, Updated: l.Updated, Context: l.Context})
	}
	if !paged {
		reply(w, out)
		return
	}

	page := sessionPage{Sessions: out}
	if len(list) == limit {
		last := list[len(list)-1]
		page.Before = fmt.Sprintf("%d:%s", last.Updated.UnixMilli(), last.ID)
	}
	reply(w, page)
}

func (s *Server) sessionMessages(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if strings.ContainsAny(id, `/\`) || id == "." || id == ".." {
		fail(w, http.StatusBadRequest, errors.New("bad session id"))
		return
	}
	// A session from before the journal has nothing to show.
	journal, err := events.Journal(s.events.Dir, id)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	// With ?limit= the messages come in pages, the latest first, each
	// with where the one before it ends, which ?before= takes.
	query := r.URL.Query()
	limit, paged, err := pageLimit(query.Get("limit"))
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}

	end := len(journal)
	if b := query.Get("before"); b != "" {
		n, err := strconv.Atoi(b)
		if err != nil || n < 0 {
			fail(w, http.StatusBadRequest, errors.New("bad before"))
			return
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
		reply(w, list)
		return
	}

	page := messagePage{Messages: list}
	if start > 0 {
		page.Before = strconv.Itoa(start)
	}
	reply(w, page)
}

// search finds, by ?q=, the messages of every session, archived ones too,
// that hold each of its words, the latest first, each with its session.
func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	limit, _, err := pageLimit(query.Get("limit"))
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if limit <= 0 {
		limit = 50
	}
	all, err := s.chat.Sessions(r.Context(), store.Everywhere, "", nil, 1<<20)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	sessions := make(map[string]store.Session, len(all))
	for _, l := range all {
		sessions[l.ID] = l
	}

	// A journal den keeps no session for is one it is deleting.
	kept := func(id string) bool { _, ok := sessions[id]; return ok }
	found, err := events.Search(r.Context(), s.events.Dir, query.Get("q"), limit, kept)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}

	results := []hit{}
	for _, e := range found {
		l := sessions[e.Session]
		results = append(results, hit{
			Session: session{ID: l.ID, Kind: string(l.Kind), Parent: l.Parent, Job: l.Job, Title: l.Title, Archived: l.Archived, Updated: l.Updated},
			Message: message{Key: e.Key, Mine: e.Type == events.Message, Text: e.Text, At: e.At, Failed: e.Failed, Files: e.Files, Memory: e.Memory},
		})
	}
	reply(w, map[string]any{"results": results})
}

func (s *Server) sessionFile(w http.ResponseWriter, r *http.Request) {
	id, file := r.PathValue("id"), r.PathValue("file")
	if strings.ContainsAny(id+file, `/\`) || id == ".." || file == ".." {
		fail(w, http.StatusBadRequest, errors.New("bad file name"))
		return
	}
	http.ServeFile(w, r, s.events.FilePath(id, file))
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// The user confirmed the delete, so a turn that runs there stops
	// first rather than keeping the session.
	if s.chat.StopSession(r.Context(), id) {
		settle, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		err := s.chat.Settle(settle, id)
		cancel()
		if err != nil {
			fail(w, http.StatusConflict, errors.New("the turn in this session has not stopped yet"))
			return
		}
	}
	if status, err := s.drop(r.Context(), id); err != nil {
		fail(w, status, err)
		return
	}

	// A client that was in the session is in none now, so the apps
	// read the setup again.
	s.events.Publish(events.Event{Type: events.Settings})
	reply(w, map[string]string{"id": id})
}

func (s *Server) openSession(w http.ResponseWriter, r *http.Request) {
	if err := s.chat.Open(r.Context(), r.PathValue("id")); err != nil {
		fail(w, http.StatusNotFound, err)
		return
	}
	s.setup(w, r)
}

func (s *Server) newSession(w http.ResponseWriter, r *http.Request) {
	if err := s.chat.Open(r.Context(), ""); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	s.setup(w, r)
}

func (s *Server) sendMessage(w http.ResponseWriter, r *http.Request) {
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
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMessage)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.Text) == "" && len(req.Files) == 0 {
		fail(w, http.StatusBadRequest, errors.New("nothing to send"))
		return
	}
	if (req.New || req.Capture) && req.Session != "" {
		fail(w, http.StatusBadRequest, errors.New("a new message goes to no session"))
		return
	}

	// The turn outlives the request; its reply comes as an event.
	if req.New || req.Capture {
		start := s.chat.Start
		if req.Capture {
			start = s.chat.Capture
		}
		session, err := start(context.WithoutCancel(r.Context()), req.Text, req.Files)
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		reply(w, map[string]any{"sent": true, "session": session})
		return
	}
	if err := s.chat.Post(context.WithoutCancel(r.Context()), req.Text, req.Session, req.Files); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	reply(w, map[string]bool{"sent": true})
}

// transcribe turns the audio in the body into text for the user to send.
func (s *Server) transcribe(w http.ResponseWriter, r *http.Request) {
	audio, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDictation))
	if err != nil {
		fail(w, http.StatusRequestEntityTooLarge, err)
		return
	}
	if len(audio) == 0 {
		fail(w, http.StatusBadRequest, errors.New("no audio"))
		return
	}

	text, err := transcribe.Text(r.Context(), s.cfg, "dictation.wav", audio)
	switch {
	case errors.Is(err, transcribe.ErrNotConfigured):
		fail(w, http.StatusConflict, err)
		return
	case err != nil:
		fail(w, http.StatusInternalServerError, err)
		return
	}
	reply(w, map[string]string{"text": text})
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	list, err := s.chat.Jobs(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	reply(w, list)
}

func (s *Server) readMemory(w http.ResponseWriter, r *http.Request) {
	m, err := memory.Read(s.cfg)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	reply(w, m)
}

func (s *Server) writeMemory(w http.ResponseWriter, r *http.Request) {
	var m memory.Memory
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	err := memory.Write(s.cfg, m)
	switch {
	case errors.Is(err, memory.ErrChanged):
		fail(w, http.StatusConflict, err)
		return
	case err != nil:
		fail(w, http.StatusInternalServerError, err)
		return
	}

	m, err = memory.Read(s.cfg)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	reply(w, m)
}

func (s *Server) readToday(w http.ResponseWriter, r *http.Request) {
	tasks, err := today.Tasks(s.cfg)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	reply(w, map[string]any{"tasks": tasks})
}

// checkTask ticks the to-do at its index in the list, or unticks it, while it
// still reads the text the app showed.
func (s *Server) checkTask(w http.ResponseWriter, r *http.Request) {
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 {
		fail(w, http.StatusBadRequest, fmt.Errorf("no to-do %q", r.PathValue("index")))
		return
	}
	var req struct {
		Text string `json:"text"`
		Done bool   `json:"done"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}

	err = today.Check(s.cfg, index, req.Text, req.Done)
	switch {
	case errors.Is(err, today.ErrChanged):
		fail(w, http.StatusConflict, err)
		return
	case err != nil:
		fail(w, http.StatusInternalServerError, err)
		return
	}

	tasks, err := today.Tasks(s.cfg)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	reply(w, map[string]any{"tasks": tasks})
}

func (s *Server) stop(w http.ResponseWriter, r *http.Request) {
	// With a session, only its turn stops; without, everything does.
	var req struct {
		Session string `json:"session"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if req.Session != "" {
		reply(w, map[string]bool{"stopped": s.chat.StopSession(r.Context(), req.Session)})
		return
	}
	reply(w, map[string]bool{"stopped": s.chat.Stop(r.Context())})
}

func (s *Server) retry(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.chat.Retry(r.Context(), id)
	switch {
	case errors.Is(err, chat.ErrNothingHeld):
		fail(w, http.StatusConflict, err)
		return
	case err != nil:
		fail(w, http.StatusInternalServerError, err)
		return
	}
	reply(w, map[string]string{"id": id})
}

func (s *Server) continueSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.chat.Continue(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		fail(w, http.StatusNotFound, fmt.Errorf("no session %s", id))
		return
	case err != nil:
		fail(w, http.StatusInternalServerError, err)
		return
	}
	reply(w, map[string]string{"id": id})
}

// compact starts compacting a session. It runs on after the answer; the
// session's events say how it went.
func (s *Server) compact(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.chat.Compact(r.Context(), id)
	switch {
	case errors.Is(err, chat.ErrUnknown):
		fail(w, http.StatusNotFound, fmt.Errorf("no session %s", id))
		return
	case errors.Is(err, chat.ErrBusy):
		fail(w, http.StatusConflict, err)
		return
	case err != nil:
		fail(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// addDevice keeps a phone's token for pushes, which it gives each time it
// starts.
func (s *Server) addDevice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := push.Add(s.cfg, req.Token); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listQuestions(w http.ResponseWriter, r *http.Request) {
	reply(w, s.ask.Pending())
}

func (s *Server) answer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Answer string `json:"answer"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	outcome, ok := answers[req.Answer]
	if !ok {
		fail(w, http.StatusBadRequest, fmt.Errorf("the answer is allow, deny, always, or hour, not %q", req.Answer))
		return
	}
	text, found := s.ask.Answer(r.PathValue("id"), outcome)
	if !found {
		fail(w, http.StatusGone, errors.New("this question no longer waits"))
		return
	}
	reply(w, map[string]string{"text": text})
}

// listRules lists the kinds of action the user allowed for good, oldest
// first, then those allowed for an hour, with when each ends; deleting one
// has den ask about that kind again.
func (s *Server) listRules(w http.ResponseWriter, r *http.Request) {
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
	reply(w, list)
}

func (s *Server) forgetRule(w http.ResponseWriter, r *http.Request) {
	if _, found := s.ask.Forget(r.PathValue("id")); !found {
		fail(w, http.StatusNotFound, errors.New("that rule is already gone"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listResults(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	list := append([]events.Event{}, s.results...)
	s.mu.Unlock()
	reply(w, list)
}

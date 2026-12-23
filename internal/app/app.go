// Package app serves den to its app over HTTP: the chat, its sessions and
// models, the questions den asks, and a stream of what happens.
//
// Every request carries a token that den app pair printed, one for each
// device. den keeps only their hashes, among its secrets, so the agent can neither read it nor find it
// in a file. The server speaks TLS with its own certificate, which the app
// trusts by the pin in the den:// link. It listens on every address in the
// container; the host publishes the port only on the address den app pair
// chose, 127.0.0.1 by default.
package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/unsady/den/internal/api"
	"github.com/unsady/den/internal/approve"
	"github.com/unsady/den/internal/chat"
	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/events"
	"github.com/unsady/den/internal/push"
	"github.com/unsady/den/internal/store"
	"github.com/unsady/den/internal/transcribe"
)

// Port is where the server listens in the container.
const Port = 4400

// tokenFile holds the hashes of the app's tokens, one a line, among den's
// secrets.
const tokenFile = "app_token"

// Chat is what the app does with the chat.
type Chat interface {
	Post(ctx context.Context, text, session string, files []chat.File) error
	Start(ctx context.Context, text string, files []chat.File) (string, error)
	Capture(ctx context.Context, text string, files []chat.File) (string, error)
	Stop(ctx context.Context) bool
	StopSession(ctx context.Context, session string) bool
	Interrupt(ctx context.Context, session string) (stopped, untouched bool)
	OneMessage(session string) bool
	Settle(ctx context.Context, session string) error
	Retry(ctx context.Context, session string) error
	Holds(ctx context.Context, session string) bool
	Continue(ctx context.Context, session string) error
	Compact(ctx context.Context, session string) error
	Open(ctx context.Context, session string) error
	Setup(ctx context.Context) (chat.Setup, error)
	Models(ctx context.Context, provider string) ([]chat.Model, error)
	ChooseModel(ctx context.Context, provider, model string) error
	ChooseEffort(ctx context.Context, level string) error
	ChooseSecond(ctx context.Context, provider, model string) error
	ChooseSecondEffort(ctx context.Context, level string) error
	Sessions(ctx context.Context, shelf store.Shelf, job string, before *store.Mark, limit int) ([]store.Session, error)
	Archive(ctx context.Context, session string, archived bool) error
	Jobs(ctx context.Context) ([]chat.Job, error)
}

// Asker is what the app does with the questions den asks.
type Asker interface {
	Pending() []events.Event
	Answer(id, outcome string) (string, bool)
	Rules() []approve.Rule
	Hours() []approve.Rule
	Forget(id string) (approve.Rule, bool)
}

// Drop deletes a session. Its error carries the HTTP status that suits it,
// as api.Status gives one.
type Drop func(ctx context.Context, id string) error

// StopRun stops the den map or den run run id. Its error carries the HTTP status that
// suits it, as api.Status gives one.
type StopRun func(id string) error

type Server struct {
	cfg     config.Config
	chat    Chat
	ask     Asker
	drop    Drop
	stopRun StopRun
	events  *events.Hub

	mu sync.Mutex
	// results are the latest job results and notices, for an app that was
	// away when they came.
	results []events.Event
	// runs are the lines of the runs going on, by the session that
	// started them.
	runs map[string][]events.Progress
	// dictations are the ones the apps are streaming, by id.
	dictations map[string]*dictation
}

// keptResults is how many results and notices the server keeps.
const keptResults = 50

func New(cfg config.Config, chat Chat, ask Asker, drop Drop, stopRun StopRun, hub *events.Hub) *Server {
	return &Server{cfg: cfg, chat: chat, ask: ask, drop: drop, stopRun: stopRun, events: hub, runs: map[string][]events.Progress{}, dictations: map[string]*dictation{}}
}

// Serve listens on addr until ctx ends.
func (s *Server) Serve(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	ln = tls.NewListener(ln, &tls.Config{GetCertificate: (&certs{cfg: s.cfg}).get})
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	go s.keep(ctx)

	log.Printf("app: listening on %s", addr)
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// keep holds on to the latest results and notices, and the runs going on,
// until ctx ends.
func (s *Server) keep(ctx context.Context) {
	list, stop := s.events.Listen()
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case e, open := <-list:
			// The hub dropped a listener that fell behind: listen again.
			if !open {
				stop()
				list, stop = s.events.Listen()
				continue
			}
			s.mu.Lock()
			switch {
			case e.Type == events.Run && len(e.Runs) == 0:
				delete(s.runs, e.Session)
			case e.Type == events.Run:
				s.runs[e.Session] = e.Runs
			case e.Type == events.Result || e.Type == events.Notice:
				s.results = append(s.results, e)
				if len(s.results) > keptResults {
					s.results = s.results[len(s.results)-keptResults:]
				}
			}
			s.mu.Unlock()
		}
	}
}

// Pair makes a new token for one more device and returns it with the pin of
// the server's certificate; the tokens made before keep working. Only the
// token's hash is kept.
func Pair(cfg config.Config) (string, string, error) {
	cert, err := certificate(cfg)
	if err != nil {
		return "", "", err
	}

	token := rand.Text()
	sum := sha256.Sum256([]byte(token))
	if err := os.MkdirAll(cfg.Secrets, 0o700); err != nil {
		return "", "", err
	}

	path := filepath.Join(cfg.Secrets, tokenFile)
	kept, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}

	hashes := append(strings.Fields(string(kept)), hex.EncodeToString(sum[:]))
	if err := os.WriteFile(path, []byte(strings.Join(hashes, "\n")+"\n"), 0o600); err != nil {
		return "", "", err
	}
	return token, pin(cert), nil
}

// Unpair forgets every token, so no app gets in until the next Pair, every
// phone, so none hears of what comes after, and the certificate, so the next
// Pair's link is the only one that pins the new one.
func Unpair(cfg config.Config) error {
	for _, name := range []string{tokenFile, certFile} {
		err := os.Remove(filepath.Join(cfg.Secrets, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return push.Forget(cfg)
}

// allowed says whether r carries one of the tokens. The hashes are read on
// every request, so a new pairing applies at once.
func (s *Server) allowed(r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return false
	}
	want, err := os.ReadFile(filepath.Join(s.cfg.Secrets, tokenFile))
	if err != nil {
		return false
	}

	sum := sha256.Sum256([]byte(token))
	got := []byte(hex.EncodeToString(sum[:]))
	for _, line := range strings.Fields(string(want)) {
		if subtle.ConstantTimeCompare(got, []byte(line)) == 1 {
			return true
		}
	}
	return false
}

// heartbeat keeps the stream open through proxies and tells the app it is
// still connected.
var heartbeat = 25 * time.Second

// stream sends the events as they happen, as server-sent events.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) error {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return errors.New("streaming is not supported")
	}
	list, stop := s.events.Listen()
	defer stop()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	// The first line tells the app it is connected.
	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	t := time.NewTicker(heartbeat)
	defer t.Stop()
	for {
		select {
		case <-r.Context().Done():
			return nil
		case <-t.C:
			fmt.Fprint(w, ": ping\n\n")
		case e, open := <-list:
			if !open {
				return nil
			}
			data, _ := json.Marshal(e)
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
		flusher.Flush()
	}
}

// choice is the body of the requests that choose a model or an effort.
type choice struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Effort   string `json:"effort"`
}

// session is one session in the app's list.
type session struct {
	ID string `json:"id"`
	// Kind is chat, bg for a /bg task's session, or job for a job run's.
	Kind string `json:"kind"`
	// Parent is the session it was started from, if any.
	Parent string `json:"parent,omitempty"`
	// Job names the job a job run's session is of, such as
	// nightly-reflect for den's own nightly review.
	Job string `json:"job,omitempty"`
	// Title is empty until den names the session.
	Title string `json:"title,omitempty"`
	// Archived marks a session in the archive.
	Archived bool      `json:"archived,omitempty"`
	Updated  time.Time `json:"updated"`
	// Context is its size after its last turn, in tokens, 0 when unknown.
	Context int `json:"context,omitempty"`
}

// hit is a message search found, with its session.
type hit struct {
	Session session `json:"session"`
	Message message `json:"message"`
}

// message is one message of a session as the user saw it.
type message struct {
	// Key is the event's that brought it, empty in a journal older than keys.
	Key string `json:"key,omitempty"`
	// Mine marks the user's message; the others are den's.
	Mine   bool      `json:"mine"`
	Text   string    `json:"text"`
	At     time.Time `json:"at"`
	Failed bool      `json:"failed,omitempty"`
	// Retry says what the user can do about a failed turn, as events.Event's.
	Retry string `json:"retry,omitempty"`
	// Files are the files den sent with it, each of which
	// GET /sessions/{id}/files/{file} returns.
	Files []events.Attachment `json:"files,omitempty"`
	// Memory says its turn changed the agent's memory, as events.Event's.
	Memory *events.Memory `json:"memory,omitempty"`
	// Compacted marks where den compacted the session; such a message has
	// no text.
	Compacted *compaction `json:"compacted,omitempty"`
}

// compaction is how big a session was before den compacted it and after,
// in tokens.
type compaction struct {
	Before int `json:"before"`
	After  int `json:"after"`
}

// API is the version of what den and the app say to each other. It goes up
// with each change an app built for the one before would misread, so an app
// that speaks another version tells the user which side to update.
const API = 1

// setup answers with the chat's setup and the API, after a change to it.
func (s *Server) setup(w http.ResponseWriter, r *http.Request) error {
	setup, err := s.chat.Setup(r.Context())
	if err != nil {
		return err
	}
	s.mu.Lock()
	runs := maps.Clone(s.runs)
	s.mu.Unlock()
	return api.JSON(w, http.StatusOK, struct {
		chat.Setup
		// Runs are the runs going on in den's background, by session.
		Runs map[string][]events.Progress `json:"runs"`
		// Voice is whether den turns speech into text, for the apps'
		// dictation.
		Voice bool `json:"voice"`
		API   int  `json:"api"`
	}{setup, runs, transcribe.Ready(s.cfg), API})
}

// A page of sessions or messages, and where the next one starts, empty
// after the last.
type sessionPage struct {
	Sessions []session `json:"sessions"`
	Before   string    `json:"before,omitempty"`
}

type messagePage struct {
	Messages []message `json:"messages"`
	Before   string    `json:"before,omitempty"`
}

// maxMessage is the most a message from the app may weigh: 20 MB of files,
// as much as Telegram lets den download, in base64, which is a third
// larger, with room for the text.
const maxMessage = 32 << 20

// maxDictation is the most a dictation may weigh: ten minutes of the
// 16 kHz mono WAV the apps record.
const maxDictation = 20 << 20

// maxPage is the most a page holds.
const maxPage = 200

// pageLimit reads ?limit=: how many a page holds, and whether one was asked.
func pageLimit(s string) (int, bool, error) {
	if s == "" {
		return 0, false, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, false, errors.New("bad limit")
	}
	return min(n, maxPage), true, nil
}

// sessionMark reads ?before= of a page of sessions: the milliseconds and
// the id where the page before ended.
func sessionMark(s string) (*store.Mark, error) {
	if s == "" {
		return nil, nil
	}
	at, id, ok := strings.Cut(s, ":")
	ms, err := strconv.ParseInt(at, 10, 64)
	if !ok || err != nil || id == "" {
		return nil, errors.New("bad before")
	}
	return &store.Mark{Updated: time.UnixMilli(ms), ID: id}, nil
}

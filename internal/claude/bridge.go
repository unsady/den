package claude

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// bridge holds the claude processes that answer fx, one per conversation
// in progress, and the secret that guards their MCP endpoint.
type bridge struct {
	mu       sync.Mutex
	secret   string
	sessions map[string]*session
	// closed are the conversations whose process ended, which claude
	// resumes from their transcripts, the oldest first.
	closed []*closedSession
	// legacy are the conversations an older den kept, until a request
	// takes each (see legacyFile).
	legacy []*closedSession
	// idle is how long a session waits for its next turn before its
	// process is closed, and max how many processes may live at once.
	// Zero takes the default.
	idle time.Duration
	max  int
	// free reports the memory the container has left, and false when it
	// cannot tell. Zero reads the cgroup.
	free func() (int64, bool)
	// closing is set once Close begins, which then waits for the requests
	// in active.
	closing bool
	active  sync.WaitGroup
}

// minFree is the memory a process over the limit needs, with some to
// spare: a claude process takes about 230 MB.
const minFree = 300 << 20

// errNoMemory is why a process over the limit does not start.
var errNoMemory = errors.New("den has no memory for another Claude process; it retries")

// freeMemory is what the container's cgroup has left. Without a limit or a
// cgroup v2 it cannot tell.
func freeMemory() (int64, bool) {
	limit, ok := cgroupValue("/sys/fs/cgroup/memory.max")
	if !ok {
		return 0, false
	}
	used, ok := cgroupValue("/sys/fs/cgroup/memory.current")
	if !ok {
		return 0, false
	}
	// Most of what the cgroup holds can be the files' cache, which the
	// kernel gives back when a process needs memory: count it as free.
	data, _ := os.ReadFile("/sys/fs/cgroup/memory.stat")
	return limit - used + inactiveFile(string(data)), true
}

// inactiveFile reads the cache the kernel takes back first from a cgroup's
// memory.stat, or 0.
func inactiveFile(stat string) int64 {
	for line := range strings.Lines(stat) {
		if v, ok := strings.CutPrefix(line, "inactive_file "); ok {
			n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return n
		}
	}
	return 0
}

// cgroupValue reads a number from a cgroup file; "max" is no limit.
func cgroupValue(path string) (int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return n, err == nil
}

// closedSession is what the bridge keeps of a session to resume it.
type closedSession struct {
	// conv is fx's session of the conversation, owner the den session it
	// belongs to, and model the one claude ran it on.
	conv, owner, model string
	claudeID           string
	seen               []string
	echo               string
	// interrupted says the last turn was stopped, and stopped are its calls
	// that ran then.
	interrupted bool
	stopped     []string
	// compact says that claude compacts the conversation before its next
	// turn.
	compact bool
	// why is the reason the process was closed.
	why string
	// exited is closed when the process has ended.
	exited <-chan struct{}
}

// systemChanged and keyChanged are why a session cannot take a request as
// it is: claude takes them only when it starts, so the conversation
// resumes in a new process.
const (
	systemChanged = "system prompt or effort changed"
	keyChanged    = "model or tools changed"
)

// turnFailed is why a request that repeats a failed turn after its tools
// ran is not taken: claude has the turn, and the user's next message goes
// on from it.
const turnFailed = "Claude's last turn failed after its tools ran: write your next message to go on"

func (b *bridge) idleFor() time.Duration {
	if b.idle == 0 {
		return 5 * time.Minute
	}
	return b.idle
}

func (b *bridge) limit() int {
	if b.max == 0 {
		return 2
	}
	return b.max
}

// session is one claude process and what it has been told.
type session struct {
	id string
	// conv is fx's session of the conversation, empty for a request that
	// names none, owner the den session it belongs to, and key what the
	// process cannot change: the model and the tools.
	conv, owner, key string
	model            string
	tools            []tool

	cmd    *exec.Cmd
	dir    string
	events chan event
	// exit says why claude stopped, once events is closed.
	exit string
	// done is closed when the process is told to stop or has stopped, and
	// exited when it has ended.
	done   chan struct{}
	exited chan struct{}
	once   sync.Once
	// resumed says that the process was started with --resume.
	resumed bool
	// system is the fingerprint of the system prompt the process runs with.
	system string

	// write guards stdin.
	write sync.Mutex
	stdin io.WriteCloser

	mu sync.Mutex
	// claudeID is claude's own name for the conversation, for --resume.
	claudeID string
	// busy says that a request is being answered, and lastUsed when the
	// session was last. The timer closes the session when it stays idle.
	busy     bool
	lastUsed time.Time
	timer    *time.Timer
	// seen are the fingerprints of fx's messages that claude knows.
	seen []string
	// emitted are the tool calls fx was asked to run, and echo is the
	// fingerprint of the assistant message that carried them.
	emitted []string
	echo    string
	// interrupted says the last turn was stopped, and stopped are its calls
	// that ran then.
	interrupted bool
	stopped     []string
	// results hold each tool call's answer: for the MCP call that waits
	// for it, or for the one that has not come yet.
	results map[string]chan toolResult
	// compact says that claude compacts the conversation before its next
	// turn, and before and beforeEcho are what claude had before the turn.
	compact    bool
	before     []string
	beforeEcho string
	// userTurn says that the turn s is claimed for is a user turn, which
	// claude takes again when it fails; forgotten that the session was
	// deleted, so nothing keeps it.
	userTurn  bool
	forgotten bool
}

// request is the part of fx's Chat Completions request the bridge reads.
// fx's agent requests name their session, and a subagent's its parent's,
// and leave out the first From messages, which the bridge already took.
type request struct {
	Model         string    `json:"model"`
	Effort        string    `json:"reasoning_effort"`
	Stream        bool      `json:"stream"`
	Messages      []message `json:"messages"`
	Tools         []tool    `json:"tools"`
	Session       string    `json:"session"`
	ParentSession string    `json:"parent_session"`
	From          int       `json:"from"`
}

type message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []toolCall      `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type tool struct {
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// check refuses a message with content the bridge cannot pass to claude:
// a part other than text or an inline picture.
func (m message) check() error {
	if len(m.Content) == 0 || m.Content[0] != '[' {
		return nil
	}
	var parts []struct {
		Type     string `json:"type"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(m.Content, &parts); err != nil {
		return fmt.Errorf("a %s message has content the bridge cannot read: %v", m.Role, err)
	}
	for _, p := range parts {
		switch {
		case p.Type == "text":
		case p.Type == "image_url" && strings.HasPrefix(p.ImageURL.URL, "data:") && strings.Contains(p.ImageURL.URL, ";base64,"):
		case p.Type == "image_url":
			return fmt.Errorf("a %s message has a picture by link, which the bridge cannot pass to Claude", m.Role)
		default:
			return fmt.Errorf("a %s message has a %q part, which the bridge cannot pass to Claude", m.Role, p.Type)
		}
	}
	return nil
}

// text is the message's text, whether fx sent it whole or in parts.
func (m message) text() string {
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	json.Unmarshal(m.Content, &parts)
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// image is a picture fx sent, in base64.
type image struct {
	mediaType, data string
}

// images are the message's pictures, which fx sends as data URLs.
func (m message) images() []image {
	var parts []struct {
		Type     string `json:"type"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	json.Unmarshal(m.Content, &parts)
	var images []image
	for _, p := range parts {
		rest, ok := strings.CutPrefix(p.ImageURL.URL, "data:")
		if p.Type != "image_url" || !ok {
			continue
		}
		if mediaType, data, ok := strings.Cut(rest, ";base64,"); ok {
			images = append(images, image{mediaType, data})
		}
	}
	return images
}

// turn is what claude is told in one user turn.
type turn struct {
	text   string
	images []image
}

func (t turn) empty() bool { return t.text == "" && len(t.images) == 0 }

// toolResult is fx's answer to a tool call.
type toolResult struct {
	text   string
	images []image
}

// fingerprint identifies a message by what matters to the model. A tool
// call is known by its id, not its arguments: fx may send them back
// rewritten, with fields it filled in.
func fingerprint(m message) string {
	calls := make([][2]string, len(m.ToolCalls))
	for i, c := range m.ToolCalls {
		calls[i] = [2]string{c.ID, c.Function.Name}
	}
	data, _ := json.Marshal(struct {
		Role, Content string
		Calls         [][2]string
		ID            string
	}{m.Role, m.text(), calls, m.ToolCallID})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// models are the names claude takes for a model.
var models = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Chat answers fx's Chat Completions request with claude.
func (c *Claude) Chat(w http.ResponseWriter, r *http.Request, body []byte) {
	var req request
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !models.MatchString(req.Model) {
		http.Error(w, fmt.Sprintf("%q is not a Claude model", req.Model), http.StatusBadRequest)
		return
	}
	if req.Effort != "" && !slices.Contains(Efforts, req.Effort) {
		http.Error(w, fmt.Sprintf("Claude has no effort %q, only %s", req.Effort, strings.Join(Efforts, ", ")), http.StatusBadRequest)
		return
	}
	if req.From < 0 || req.From > 0 && req.Session == "" {
		http.Error(w, "a request that leaves out messages must name its session", http.StatusBadRequest)
		return
	}
	c.bridge.mu.Lock()
	if c.bridge.closing {
		c.bridge.mu.Unlock()
		http.Error(w, "den is stopping", http.StatusServiceUnavailable)
		return
	}
	c.bridge.active.Add(1)
	c.bridge.mu.Unlock()
	defer c.bridge.active.Done()

	token, err := c.Token()
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	// After an update the daemon may still be downloading the new claude:
	// wait for it rather than fail the turn.
	// The download goes on when the user stops the reply, but the reply
	// does not wait for it: the lock does not heed the context.
	if c.bin == "" {
		installed := make(chan error, 1)
		go func() { installed <- c.Install(context.WithoutCancel(r.Context())) }()
		select {
		case err := <-installed:
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
		case <-r.Context().Done():
			return
		}
	}

	var system []string
	var msgs []message
	for _, m := range req.Messages {
		if err := m.check(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if m.Role == "system" || m.Role == "developer" {
			system = append(system, m.text())
			continue
		}
		msgs = append(msgs, m)
	}
	if len(msgs) == 0 {
		http.Error(w, "the request has no messages", http.StatusBadRequest)
		return
	}
	conv, owner := req.Session, c.ownerOf(req.Session, req.ParentSession)
	prompt := strings.Join(system, "\n\n")
	fps := make([]string, len(msgs))
	for i, m := range msgs {
		fps[i] = fingerprint(m)
	}
	if req.From > 0 {
		// The messages fx left out are known only by their fingerprints.
		known, err := c.known(conv, req.From)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		fps = append(known, fps...)
		msgs = append(make([]message, req.From), msgs...)
	}
	toolsJSON, _ := json.Marshal(req.Tools)
	sum := sha256.Sum256([]byte(req.Model + "\x00" + string(toolsJSON)))
	key := hex.EncodeToString(sum[:])

	rep := &reply{w: w, stream: req.Stream, id: "chatcmpl-" + randomHex(8), model: req.Model}

	s, t, why := c.resume(msgs, fps, key, conv, digest(req.Effort+"\x00"+prompt))
	if s == nil {
		var resume string
		var closed *closedSession
		if conv != "" {
			// A process that holds calls for this conversation waits for
			// answers that will not come.
			c.interruptHeld(conv)

			if req.From == 0 {
				c.adopt(msgs, fps, conv, owner)
			}
			var tail []message
			var reason string
			closed, tail, reason = c.reopen(msgs, fps, conv)
			if reason != "" {
				why = reason
			}
			if closed != nil {
				// Two processes must not write the same transcript.
				select {
				case <-closed.exited:
				case <-time.After(10 * time.Second):
				}
				resume, t = closed.claudeID, joinUsers(tail)
				log.Printf("claude: resumed %s process for %d messages: %s", req.Model, len(msgs), closed.why)
			}
		}
		if closed == nil {
			// claude takes no history it has not lived: only a
			// conversation that starts here gets a new process.
			known := c.knows(conv)
			if known || req.From > 0 || slices.ContainsFunc(msgs, func(m message) bool { return m.Role != "user" }) {
				log.Printf("claude: no conversation for %d messages: %s", len(msgs), why)
				switch {
				case why == turnFailed:
					http.Error(w, why, http.StatusConflict)
				case known:
					http.Error(w, "Claude cannot continue this conversation ("+why+"): start a new chat", http.StatusConflict)
				default:
					http.Error(w, "Claude cannot take a conversation it did not have from its start ("+why+"): start a new chat", http.StatusConflict)
				}
				return
			}
			t = joinUsers(msgs)
			log.Printf("claude: new %s process: %s", req.Model, why)
		}

		var err error
		s, err = c.start(token, req, prompt, conv, owner, key, resume)
		if err == nil && closed != nil {
			s.compact, s.before, s.beforeEcho = closed.compact, closed.seen, closed.echo
		}
		if err == nil {
			s.userTurn = true
		}
		if err != nil && closed != nil {
			// fx retries, and the retry resumes the conversation.
			c.bridge.mu.Lock()
			c.bridge.closed = append(c.bridge.closed, closed)
			c.bridge.mu.Unlock()
		}
		if errors.Is(err, errNoMemory) {
			w.Header().Set("Retry-After", "30")
			http.Error(w, err.Error(), http.StatusTooManyRequests)
			return
		}
		if err != nil {
			log.Printf("claude: %v", err)
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		s.mu.Lock()
		s.seen = fps
		s.mu.Unlock()
	}
	if !t.empty() {
		// A compaction the user asked for comes before the turn; one that
		// fails leaves claude where it was.
		if err := c.compactDue(s); err != nil {
			log.Printf("claude: compacting: %v", err)
			s.mu.Lock()
			s.seen, s.echo = s.before, s.beforeEcho
			s.free()
			s.mu.Unlock()
			c.save(s)
			c.rest(s)
			http.Error(w, "Claude could not compact the conversation: "+err.Error(), http.StatusBadGateway)
			return
		}
		if err := s.send(userTurn(t)); err != nil {
			// claude did not get the turn: its conversation resumes
			// from before it.
			s.mu.Lock()
			s.seen, s.echo = s.before, s.beforeEcho
			s.free()
			s.mu.Unlock()
			c.bridge.mu.Lock()
			c.retire(s, "claude stopped: "+s.exit)
			c.bridge.mu.Unlock()
			http.Error(w, "claude stopped: "+s.exit, http.StatusBadGateway)
			return
		}
	}
	c.relay(r.Context(), s, rep)
}

// resume finds the conversation's live session that the request
// continues, and the user turn to send it, if any. A session continues in
// two ways: it waits for tool results, and the request is what it has
// seen, plus the assistant message that asked for the tools, plus one
// result for each tool it asked for; or it is idle, and the request is
// what it has seen, plus its last answer, plus new user messages. Without
// one, it says why the conversation's own session did not fit. A request
// that names no session continues none.
func (c *Claude) resume(msgs []message, fps []string, key, conv, system string) (*session, turn, string) {
	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	why := "no session"
	if conv == "" {
		return nil, turn{}, "a request of its own"
	}
	for _, s := range c.bridge.sessions {
		if s.conv != conv {
			continue
		}
		t, reason := s.take(msgs, fps, key, system)
		if reason == "" {
			return s, t, ""
		}
		if reason == systemChanged || reason == keyChanged {
			// Its history is still good: the conversation resumes in
			// a new process with the new settings.
			c.retire(s, reason)
		}
		why = reason
	}
	return nil, turn{}, why
}

// take gives the request to s, with the user turn it adds, or says why it
// is not s's. The caller holds c.bridge.mu.
func (s *session) take(msgs []message, fps []string, key, system string) (turn, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.busy:
		return turn{}, "busy"
	case len(s.emitted) > 0:
		if s.key != key {
			return turn{}, "model or tools changed while tools ran"
		}
		return turn{}, s.takeResults(msgs, fps)
	}

	tail, reason := turnTail(msgs, fps, s.seen, s.echo, false, nil)
	if reason != "" {
		return turn{}, reason
	}
	if s.key != key {
		return turn{}, keyChanged
	}
	if s.system != system {
		return turn{}, systemChanged
	}
	s.before, s.beforeEcho, s.userTurn = s.seen, s.echo, true
	s.claim(fps)
	s.echo = ""
	return joinUsers(tail), ""
}

// takeResults delivers the tool results to s, or says why they are not
// its. The caller holds s.mu.
func (s *session) takeResults(msgs []message, fps []string) string {
	// After the results fx may send user messages: the images that tools
	// returned, then the user's steering. They go with the last result,
	// since claude waits for the results and takes no user turn.
	end := len(msgs)
	for end > 0 && msgs[end-1].Role == "user" {
		end--
	}
	var images []image
	var notes []string
	for i, m := range msgs[end:] {
		if i == 0 && len(m.images()) > 0 {
			images = m.images()
			continue
		}
		notes = append(notes, m.text())
		images = append(images, m.images()...)
	}
	n := end
	for n > 0 && msgs[n-1].Role == "tool" {
		n--
	}
	want := append(slices.Clone(s.seen), s.echo)
	if !slices.Equal(fps[:n], want) {
		i := 0
		for i < min(n, len(want)) && fps[i] == want[i] {
			i++
		}
		return fmt.Sprintf("history differs at message %d (had %d, got %d before the results)", i, len(want), n)
	}
	var ids []string
	for _, m := range msgs[n:end] {
		ids = append(ids, m.ToolCallID)
	}
	if !slices.Equal(slices.Sorted(slices.Values(ids)), slices.Sorted(slices.Values(s.emitted))) {
		return "results for other calls"
	}

	for i, m := range msgs[n:end] {
		r := toolResult{text: m.text()}
		if n+i == end-1 {
			r.images = images
			for _, note := range notes {
				r.text += "\n\n" + steeringLabel + note
			}
			if len(notes) > 0 {
				log.Printf("claude: %d user messages joined a tool result", len(notes))
			}
		}
		select {
		case s.slot(m.ToolCallID) <- r:
		default:
		}
	}
	s.before, s.beforeEcho, s.userTurn = s.seen, s.echo, false
	s.claim(fps)
	return ""
}

// steeringLabel tells claude that a message joined to a tool's result is
// the user's, not the tool's output.
const steeringLabel = "The user wrote while the tool ran; this is not the tool's output:\n"

// claim marks s as answering a request that has fps. The caller holds s.mu.
func (s *session) claim(fps []string) {
	s.seen, s.emitted, s.busy = fps, nil, true
	if s.timer != nil {
		s.timer.Stop()
	}
}

// turnTail is what a request adds after seen and the assistant message
// echo: user messages and nothing else. An interrupted turn has no echo,
// and fx tells of it in its own messages: its text, the calls that were
// stopped with their notices. claude keeps its own record of the
// interruption, so they are not its; its user messages are.
func turnTail(msgs []message, fps, seen []string, echo string, interrupted bool, stopped []string) ([]message, string) {
	want := slices.Clone(seen)
	if echo != "" {
		want = append(want, echo)
	}
	if len(fps) == len(want) && slices.Equal(fps, want) {
		return nil, turnFailed
	}
	if len(fps) <= len(want) || !slices.Equal(fps[:len(want)], want) {
		i := 0
		for i < min(len(fps), len(want)) && fps[i] == want[i] {
			i++
		}
		return nil, fmt.Sprintf("history differs at message %d (had %d, got %d)", i, len(want), len(fps))
	}

	// An echo that asks for tools is a turn den stopped as it ended, with
	// claude waiting for the results: its calls are the stopped ones.
	if echo != "" && !interrupted {
		if calls := msgs[len(want)-1].ToolCalls; len(calls) > 0 {
			interrupted, stopped = true, nil
			for _, c := range calls {
				stopped = append(stopped, c.ID)
			}
		}
	}

	var tail []message
	for _, m := range msgs[len(want):] {
		switch {
		case m.Role == "user":
			tail = append(tail, m)
		case interrupted && fxTells(m, stopped):
		default:
			return nil, "the new messages are not from the user"
		}
	}
	return tail, ""
}

// fxTells says whether m is fx's account of a stopped turn: an assistant
// message that calls none but the stopped calls, or a stopped call's
// notice.
func fxTells(m message, stopped []string) bool {
	switch m.Role {
	case "assistant":
		return !slices.ContainsFunc(m.ToolCalls, func(c toolCall) bool { return !slices.Contains(stopped, c.ID) })
	case "tool":
		return slices.Contains(stopped, m.ToolCallID)
	}
	return false
}

// joinUsers makes user messages one turn.
func joinUsers(msgs []message) turn {
	var t turn
	texts := make([]string, len(msgs))
	for i, m := range msgs {
		texts[i] = m.text()
		t.images = append(t.images, m.images()...)
	}
	t.text = strings.Join(texts, "\n\n")
	return t
}

// reopen takes the closed session of conv that the request continues,
// with the user turn it adds, or says why the one it has does not fit.
// The model, the tools and the system prompt may have changed: the new
// process gets the request's own.
func (c *Claude) reopen(msgs []message, fps []string, conv string) (*closedSession, []message, string) {
	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	why := ""
	for i, cs := range c.bridge.closed {
		if cs.conv != conv {
			continue
		}
		tail, reason := turnTail(msgs, fps, cs.seen, cs.echo, cs.interrupted, cs.stopped)
		if reason == "" {
			c.bridge.closed = slices.Delete(c.bridge.closed, i, i+1)
			return cs, tail, ""
		}
		why = reason
	}
	return nil, nil, why
}

// knows says whether the bridge has conv, live or closed: a request it
// does not continue must not start it over.
func (c *Claude) knows(conv string) bool {
	if conv == "" {
		return false
	}
	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	for _, s := range c.bridge.sessions {
		if s.conv == conv {
			return true
		}
	}
	return slices.ContainsFunc(c.bridge.closed, func(cs *closedSession) bool { return cs.conv == conv })
}

// rest lets s close when no turn comes. It runs before fx sees the end of
// the reply, so the next request cannot come first.
func (c *Claude) rest(s *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.timer == nil {
		s.timer = time.AfterFunc(c.bridge.idleFor(), func() { c.closeIdle(s) })
		return
	}
	s.timer.Reset(c.bridge.idleFor())
}

// closeIdle closes s if it still has nothing to do.
func (c *Claude) closeIdle(s *session) {
	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	s.mu.Lock()
	idle := !s.busy && len(s.emitted) == 0
	s.mu.Unlock()
	if idle {
		c.retire(s, "idle")
	}
}

// retire closes a session that waits for no tool results, idle or
// interrupted, and remembers it, so that a later request can resume it.
// The caller holds c.bridge.mu.
func (c *Claude) retire(s *session, why string) {
	if c.bridge.sessions[s.id] != s {
		// Retired, dropped or forgotten already.
		return
	}
	s.mu.Lock()
	s.busy = true
	cs := &closedSession{conv: s.conv, owner: s.owner, model: s.model, claudeID: s.claudeID, seen: s.seen, echo: s.echo, interrupted: s.interrupted, stopped: s.stopped, compact: s.compact, why: why, exited: s.exited}
	s.mu.Unlock()
	if why == "limit" {
		cs.why = "idle"
	}

	log.Printf("claude: closed process: %s", why)
	delete(c.bridge.sessions, s.id)
	s.shut()
	switch {
	case cs.claudeID == "":
	case cs.conv == "":
		// A request of its own is not resumed.
		go func() {
			<-cs.exited
			c.forget(cs.claudeID)
		}()
	default:
		c.bridge.closed = append(c.bridge.closed, cs)
		c.keep(cs)
	}
}

// ownerOf is the den session a conversation belongs to: a subagent's is its
// parent's. The caller does not hold c.bridge.mu.
func (c *Claude) ownerOf(conv, parent string) string {
	if parent == "" {
		return conv
	}
	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	for _, s := range c.bridge.sessions {
		if s.conv == parent && s.owner != "" {
			return s.owner
		}
	}
	for _, cs := range c.bridge.closed {
		if cs.conv == parent && cs.owner != "" {
			return cs.owner
		}
	}
	return parent
}

// known is the fingerprints of the first from messages of conv, which fx
// left out of its request since claude has them.
func (c *Claude) known(conv string, from int) ([]string, error) {
	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	var seen []string
	found := false
	for _, s := range c.bridge.sessions {
		if s.conv == conv {
			s.mu.Lock()
			seen, found = s.seen, true
			s.mu.Unlock()
			break
		}
	}
	if !found {
		for _, cs := range c.bridge.closed {
			if cs.conv == conv {
				seen, found = cs.seen, true
				break
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("Claude no longer has this conversation (fx left out %d messages): start a new chat", from)
	}
	if from > len(seen) {
		return nil, fmt.Errorf("fx left out %d messages of the conversation, but Claude took %d", from, len(seen))
	}
	return slices.Clone(seen[:from]), nil
}

// makeRoom closes the idle session used least recently when the limit of
// live processes is reached. Busy sessions are never refused for the count:
// an agent that holds a call may wait for its subagent's process. Past the
// limit, with none to close, a process starts only if memory is left.
func (c *Claude) makeRoom() error {
	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	live := len(c.bridge.sessions)
	if live < c.bridge.limit() {
		return nil
	}

	var oldest *session
	var at time.Time
	for _, s := range c.bridge.sessions {
		s.mu.Lock()
		if !s.busy && len(s.emitted) == 0 && (oldest == nil || s.lastUsed.Before(at)) {
			oldest, at = s, s.lastUsed
		}
		s.mu.Unlock()
	}
	if oldest == nil {
		log.Printf("claude: %d processes live, none idle", live)

		free := c.bridge.free
		if free == nil {
			free = freeMemory
		}
		if n, ok := free(); ok && n < minFree {
			log.Printf("claude: no memory for another process (%d live)", live)
			return errNoMemory
		}
		return nil
	}
	c.retire(oldest, "limit")
	return nil
}

// slot is where the answer to a tool call goes, for the MCP call to take.
// The caller holds s.mu.
func (s *session) slot(id string) chan toolResult {
	if s.results[id] == nil {
		s.results[id] = make(chan toolResult, 1)
	}
	return s.results[id]
}

// emit notes the tool calls that fx will run, and the message that fx will
// send back to ask for them.
func (s *session) emit(rep *reply) {
	echo := message{Role: "assistant", ToolCalls: make([]toolCall, len(rep.calls))}
	echo.Content, _ = json.Marshal(rep.text.String())
	ids := make([]string, len(rep.calls))
	for i, c := range rep.calls {
		ids[i] = c.id
		echo.ToolCalls[i].ID = c.id
		echo.ToolCalls[i].Function.Name = c.name
		echo.ToolCalls[i].Function.Arguments = c.args.String()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.emitted, s.echo = ids, fingerprint(echo)
	s.free()
}

// free lets the next request take s. It must come before fx sees the end
// of the reply: fx answers a quick tool at once. The caller holds s.mu.
func (s *session) free() {
	s.busy = false
	s.lastUsed = time.Now()
}

// finish notes the end of a turn: fx will send back the answer, and
// the session waits for the next turn.
func (s *session) finish(rep *reply) {
	echo := message{Role: "assistant"}
	echo.Content, _ = json.Marshal(rep.text.String())

	s.mu.Lock()
	defer s.mu.Unlock()
	s.emitted, s.echo = nil, fingerprint(echo)
	s.free()
}

// userTurn is the line that gives claude a turn: its text, or Claude's
// content blocks when it has images.
func userTurn(t turn) []byte {
	var content any = t.text
	if len(t.images) > 0 {
		var blocks []any
		if t.text != "" {
			blocks = append(blocks, map[string]string{"type": "text", "text": t.text})
		}
		for _, img := range t.images {
			blocks = append(blocks, map[string]any{"type": "image", "source": map[string]string{
				"type": "base64", "media_type": img.mediaType, "data": img.data,
			}})
		}
		content = blocks
	}

	var line bytes.Buffer
	enc := json.NewEncoder(&line)
	enc.SetEscapeHTML(false)
	enc.Encode(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}})
	return bytes.TrimSpace(line.Bytes())
}

// start runs a new claude for a conversation.
func (c *Claude) start(token string, req request, system, conv, owner, key, resume string) (*session, error) {
	if err := prepare(c.cfg); err != nil {
		return nil, err
	}
	// Claude files its transcripts by working directory, so resuming
	// needs the same one every time.
	if err := os.MkdirAll(WorkDir(c.cfg), 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "claude-")
	if err != nil {
		return nil, err
	}

	secret := c.secret()
	id := randomHex(16)
	mcp, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"den": map[string]any{
		"type":    "http",
		"url":     c.base + "/claude-mcp/" + id,
		"headers": map[string]string{"Authorization": "Bearer " + secret},
	}}})
	// Both go in files in the process's own folder, not in its arguments:
	// any user can read a process's arguments, the agent too, and the
	// secret would let it answer for fx. A long system prompt would also
	// pass Linux's limit for one argument.
	mcpFile, systemFile := filepath.Join(dir, "mcp.json"), filepath.Join(dir, "system.md")
	if err := os.WriteFile(mcpFile, mcp, 0o600); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	if err := os.WriteFile(systemFile, []byte(system), 0o600); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	if err := give(WorkDir(c.cfg), dir, mcpFile, systemFile); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}

	bin := c.bin
	if bin == "" {
		bin = Path(c.cfg)
	}
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--include-partial-messages", "--tools", "", "--strict-mcp-config",
		"--setting-sources", "", "--settings", `{"disableAllHooks":true}`,
		"--mcp-config", mcpFile, "--allowedTools", prefix + "*",
		"--system-prompt-file", systemFile, "--model", req.Model}
	if req.Effort != "" {
		args = append(args, "--effort", req.Effort)
	}
	if resume != "" {
		args = append(args, "--resume", resume)
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = WorkDir(c.cfg)
	cmd.Env = c.Env(token)
	runAs(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	s := &session{
		id: id, conv: conv, owner: owner, key: key, model: req.Model, tools: req.Tools,
		cmd: cmd, dir: dir, stdin: stdin,
		events:  make(chan event, 256),
		done:    make(chan struct{}),
		exited:  make(chan struct{}),
		results: map[string]chan toolResult{},
		resumed: resume != "", system: digest(req.Effort + "\x00" + system),
		busy: true,
	}
	if err := c.makeRoom(); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	// Claude asks for the tools as soon as it starts.
	c.bridge.mu.Lock()
	if c.bridge.sessions == nil {
		c.bridge.sessions = map[string]*session{}
	}
	c.bridge.sessions[id] = s
	c.bridge.mu.Unlock()

	if err := cmd.Start(); err != nil {
		c.drop(s)
		os.RemoveAll(dir)
		return nil, fmt.Errorf("starting claude: %v", err)
	}

	go c.read(s, stdout, &stderr)
	return s, nil
}

// read turns claude's stdout into events until claude stops.
func (c *Claude) read(s *session, stdout io.Reader, stderr *bytes.Buffer) {
	defer close(s.exited)
	defer close(s.events)

	var buf bytes.Buffer
	chunk := make([]byte, 64<<10)
	for {
		n, err := stdout.Read(chunk)
		buf.Write(chunk[:n])
		for {
			i := bytes.IndexByte(buf.Bytes(), '\n')
			if i < 0 {
				break
			}
			line := buf.Next(i + 1)
			var ev event
			if json.Unmarshal(line, &ev) == nil {
				if ev.SessionID != "" {
					s.mu.Lock()
					s.claudeID = ev.SessionID
					s.mu.Unlock()
				}
				select {
				case s.events <- ev:
				case <-s.done:
				}
			}
		}
		if err != nil {
			break
		}
	}

	err := s.cmd.Wait()
	s.exit = clip(stderr.String())
	if s.exit == "" && err != nil {
		s.exit = err.Error()
	}
	if s.exit == "" {
		s.exit = "it exited"
	}
	s.shut()
	c.lost(s)
	os.RemoveAll(s.dir)
}

// lost forgets the process of s, which ended on its own. An idle one ended
// between turns, and its conversation resumes from the transcript; one in
// a turn left it unfinished, and the turn fails.
func (c *Claude) lost(s *session) {
	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	if c.bridge.sessions[s.id] != s {
		return
	}
	s.mu.Lock()
	if s.busy || len(s.emitted) > 0 {
		// The turn is cut off: claude keeps what it took of it.
		s.endTurn()
		log.Printf("claude: process ended in a turn: %s", s.exit)
	}
	s.mu.Unlock()
	c.retire(s, "it exited: "+s.exit)
}

// endTurn leaves s after a turn claude did not finish. A user turn goes
// back to before it, so that fx's retry gives it again; after tools ran,
// claude keeps their results and the user's next message goes on. The
// caller holds s.mu.
func (s *session) endTurn() {
	if s.userTurn {
		s.seen, s.echo = s.before, s.beforeEcho
	} else {
		s.echo = ""
	}
	s.emitted = nil
	s.free()
}

// send writes a line to claude.
func (s *session) send(line []byte) error {
	s.write.Lock()
	defer s.write.Unlock()
	_, err := s.stdin.Write(append(line, '\n'))
	return err
}

// stop tells claude to give up what it is doing and end.
func (s *session) stop() {
	s.interrupt()
	s.shut()
}

// interrupt tells claude to give up what it is doing. Its transcript keeps
// the turn as interrupted, and the conversation can resume from it.
func (s *session) interrupt() {
	s.send([]byte(`{"type":"control_request","request_id":"den","request":{"subtype":"interrupt"}}`))
}

// shut closes claude's stdin, which ends it, and frees the MCP calls that
// wait for tool results. A claude that stays gets killed.
func (s *session) shut() {
	s.once.Do(func() {
		close(s.done)
		s.write.Lock()
		s.stdin.Close()
		s.write.Unlock()
		time.AfterFunc(10*time.Second, func() { s.cmd.Process.Kill() })
	})
}

func (c *Claude) drop(s *session) {
	c.bridge.mu.Lock()
	delete(c.bridge.sessions, s.id)
	c.bridge.mu.Unlock()
}

// interruptHeld stops the sessions of a conversation that wait for tool
// results.
func (c *Claude) interruptHeld(conv string) {
	c.bridge.mu.Lock()
	var held []*session
	for _, s := range c.bridge.sessions {
		s.mu.Lock()
		if s.conv == conv && len(s.emitted) > 0 {
			held = append(held, s)
		}
		s.mu.Unlock()
	}
	c.bridge.mu.Unlock()

	for _, s := range held {
		s.interrupt()
		// fx answers the stopped calls with its own notices.
		s.mu.Lock()
		s.echo, s.interrupted, s.stopped = "", true, slices.Clone(s.emitted)
		s.mu.Unlock()
		c.bridge.mu.Lock()
		c.retire(s, "interrupted while tools ran")
		c.bridge.mu.Unlock()
	}
}

// secret is what the MCP endpoint takes as proof of being claude.
func (c *Claude) secret() string {
	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	if c.bridge.secret == "" {
		c.bridge.secret = randomHex(32)
	}
	return c.bridge.secret
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// forget removes the transcript of a conversation the bridge can no longer
// resume: claude keeps it, with what the user said, until it is deleted.
func (c *Claude) forget(claudeID string) {
	if claudeID == "" || strings.ContainsAny(claudeID, `/\.`) {
		return
	}
	files, _ := filepath.Glob(filepath.Join(ConfigDir(c.cfg), "projects", "*", claudeID+".jsonl"))
	for _, f := range files {
		os.Remove(f)
		os.RemoveAll(strings.TrimSuffix(f, ".jsonl"))
	}
}

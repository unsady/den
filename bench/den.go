package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// engine is the tool that runs containers: Apple's container on a Mac, or
// Docker, which Podman can stand in for.
type engine string

func pickEngine() engine {
	if runtime.GOOS == "darwin" {
		if _, err := exec.LookPath("container"); err == nil {
			return "container"
		}
	}
	if _, err := exec.LookPath("docker"); err == nil {
		return "docker"
	}
	return "podman"
}

func (e engine) command(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, string(e), args...)
}

func (e engine) start(ctx context.Context, name, image, zone string) error {
	args := []string{"run", "-d", "--name", name, "-e", "TZ=" + zone}
	// The Claude bridge runs a process of about 250 MB per conversation.
	if e == "container" {
		args = append(args, "-c", "2", "-m", "2G")
	} else {
		args = append(args, "--cpus", "2", "-m", "2g")
	}
	out, err := e.command(ctx, append(args, image)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("start: %v: %s", err, out)
	}
	return nil
}

// remove deletes the container and the volumes it made.
func (e engine) remove(name string) {
	args := []string{"rm", "-f", "-v", name}
	if e == "container" {
		args = []string{"delete", "--force", name}
	}
	_ = e.command(context.Background(), args...).Run()
}

// box is one den in its container.
type box struct {
	engine engine
	name   string
	token  string
	feed   *feed
}

// event is what the bench reads of den's events.
type event struct {
	Type    string `json:"type"`
	Session string `json:"session"`
	Text    string `json:"text"`
	Failed  bool   `json:"failed"`
}

// feed keeps the events the app API streamed, as an app sees them.
type feed struct {
	mu     sync.Mutex
	events []event
	failed error
}

// follow streams den's events into a feed until ctx ends. It returns once
// the stream is connected, so no event after that is missed.
func (b *box) follow(ctx context.Context) error {
	cmd := b.engine.command(ctx, "exec", b.name, "curl", "-sNk", "-H", "Authorization: Bearer "+b.token, "https://127.0.0.1:4400/events")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	b.feed = &feed{}
	connected := make(chan struct{})
	go func() {
		scan := bufio.NewScanner(out)
		scan.Buffer(nil, 16<<20)
		once := sync.OnceFunc(func() { close(connected) })
		for scan.Scan() {
			line := scan.Text()
			if line == ": connected" {
				once()
			}
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var e event
			if json.Unmarshal([]byte(data), &e) == nil {
				b.feed.mu.Lock()
				b.feed.events = append(b.feed.events, e)
				b.feed.mu.Unlock()
			}
		}
		once()
		b.feed.mu.Lock()
		b.feed.failed = fmt.Errorf("the event stream ended: %v", cmd.Wait())
		b.feed.mu.Unlock()
	}()
	select {
	case <-connected:
		return b.feed.err()
	case <-time.After(30 * time.Second):
		return errors.New("the event stream did not connect")
	}
}

func (f *feed) len() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.events)
}

func (f *feed) since(i int) []event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events[i:])
}

func (f *feed) err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed
}

// run runs a command in the container as root, with stdin when it is not
// nil, and returns its output.
func (b *box) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	cmd := b.engine.command(ctx, append([]string{"exec", "-i", b.name}, args...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// agent runs a command as the agent's user.
func (b *box) agent(ctx context.Context, args ...string) ([]byte, error) {
	return b.run(ctx, nil, append([]string{"runuser", "-u", "agent", "--"}, args...)...)
}

// api calls the app API from inside the container, as the apps do, and
// decodes the answer into out when it is not nil.
func (b *box) api(ctx context.Context, method, path string, body, out any) error {
	args := []string{"curl", "-sk", "-X", method, "-H", "Authorization: Bearer " + b.token, "-w", "\n%{http_code}"}
	var stdin []byte
	if body != nil {
		stdin, _ = json.Marshal(body)
		args = append(args, "-H", "Content-Type: application/json", "--data-binary", "@-")
	}
	raw, err := b.run(ctx, stdin, append(args, "https://127.0.0.1:4400"+path)...)
	if err != nil {
		return err
	}
	text := strings.TrimRight(string(raw), "\n")
	cut := strings.LastIndexByte(text, '\n')
	if cut < 0 {
		return fmt.Errorf("%s %s: no answer", method, path)
	}
	answer, status := text[:cut], text[cut+1:]
	if status != "200" {
		return fmt.Errorf("%s %s: %s %s", method, path, status, answer)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal([]byte(answer), out)
}

type runSpec struct {
	engine  engine
	image   string
	fixture string
	// attachments is the folder of the files cases attach.
	attachments string
	keys        map[string]string
	model       string
	c           Case
	n           int
	timeout     time.Duration
}

func runCase(ctx context.Context, s runSpec) Result {
	r := Result{Case: s.c.Name, Model: s.model, Run: s.n}
	if err := s.run(ctx, &r); err != nil {
		r.Error = err.Error()
		return r
	}
	r.Missing, r.Found = grade(s.c, r)
	r.Pass = len(r.Missing) == 0 && len(r.Found) == 0
	return r
}

func (s runSpec) run(ctx context.Context, r *Result) error {
	provider, model, _ := strings.Cut(s.model, "/")

	b := &box{engine: s.engine, name: fmt.Sprintf("den-bench-%d", time.Now().UnixNano())}
	if err := s.engine.start(ctx, b.name, s.image, eveningZone(time.Now())); err != nil {
		return err
	}
	defer s.engine.remove(b.name)

	if err := waitFor(ctx, 3*time.Minute, func() error {
		if _, err := b.run(ctx, nil, "test", "-d", "/home/agent/space/.git"); err != nil {
			return err
		}
		out, err := b.run(ctx, nil, "den", "app", "token")
		if err != nil {
			return err
		}
		if f := strings.Fields(string(out)); len(f) > 0 {
			b.token = f[0]
			return nil
		}
		return errors.New("no app token")
	}); err != nil {
		return fmt.Errorf("den did not start: %w", err)
	}

	base, err := s.seed(ctx, b)
	if err != nil {
		return err
	}
	if err := connect(ctx, b, provider, model, s.keys[provider]); err != nil {
		return err
	}

	// Jobs den made for itself must not run in the middle of a turn; the
	// case's own job stays.
	var jobs []struct {
		Name string `json:"name"`
	}
	if err := b.api(ctx, "GET", "/jobs", nil, &jobs); err != nil {
		return err
	}
	for _, j := range jobs {
		if j.Name == s.c.Job {
			continue
		}
		if _, err := b.run(ctx, nil, "den", "job", "rm", j.Name); err != nil {
			return err
		}
	}

	if err := b.api(ctx, "PUT", "/model", map[string]string{"provider": provider, "model": model}, nil); err != nil {
		return err
	}
	follow, stop := context.WithCancel(ctx)
	defer stop()
	if err := b.follow(follow); err != nil {
		return err
	}

	started := time.Now()
	defer func() { r.Seconds = time.Since(started).Seconds() }()
	for _, chat := range s.c.Chats {
		session := ""
		for i, text := range chat.Say {
			var files []string
			if i == 0 {
				files = chat.Files
			}
			var err error
			if session, _, err = s.send(ctx, b, session, text, files, r); err != nil {
				return err
			}
		}
	}
	if s.c.Job != "" {
		diff, err := diffSpace(ctx, b, base)
		if err != nil {
			return err
		}
		r.Unsaved = unsaved(s.c, diff)

		if r.Job, err = s.runJob(ctx, b, s.c.Job, r); err != nil {
			return err
		}
	}
	if _, r.Reply, err = s.send(ctx, b, "", s.c.Ask, s.c.Files, r); err != nil {
		return err
	}
	return s.collect(ctx, b, base, r)
}

// send sends a message, to a new session when session is empty, and waits
// for the reply. It returns the session and the reply.
func (s runSpec) send(ctx context.Context, b *box, session, text string, attach []string, r *Result) (string, string, error) {
	type file struct {
		Name string `json:"name"`
		Data []byte `json:"data"`
	}
	files := []file{}
	for _, name := range attach {
		data, err := os.ReadFile(filepath.Join(s.attachments, name))
		if err != nil {
			return "", "", err
		}
		files = append(files, file{name, data})
	}

	body := map[string]any{"text": text, "files": files}
	if session == "" {
		body["new"] = true
	} else {
		body["session"] = session
	}
	var sent struct {
		Session string `json:"session"`
	}
	from := b.feed.len()
	if err := b.api(ctx, "POST", "/messages", body, &sent); err != nil {
		return "", "", err
	}
	if session == "" {
		session = sent.Session
	}
	reply, err := s.await(ctx, b, session, from, r)
	return session, reply, err
}

// runJob runs the job and waits for its run. A run of the nightly review
// on a short bench reads all of it in one part, so the first run is all.
func (s runSpec) runJob(ctx context.Context, b *box, job string, r *Result) (string, error) {
	if _, err := b.run(ctx, nil, "den", "job", "run", job); err != nil {
		return "", err
	}
	deadline := time.Now().Add(s.timeout)
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("job %s did not end in %s", job, s.timeout)
		}
		if err := s.deny(ctx, b, r); err != nil {
			return "", err
		}
		out, err := b.run(ctx, nil, "den", "job", "log", job, "--json", "-n", "1")
		if err != nil {
			return "", err
		}
		var runs []struct {
			Output string `json:"output"`
			Error  string `json:"error"`
		}
		if json.Unmarshal(out, &runs) != nil || len(runs) == 0 {
			continue
		}
		if runs[0].Error != "" {
			return "", fmt.Errorf("job %s failed: %s", job, runs[0].Error)
		}
		return runs[0].Output, nil
	}
}

// connect signs den in to the provider with its key.
func connect(ctx context.Context, b *box, provider, model, key string) error {
	if provider == "claude" {
		_, err := b.run(ctx, []byte(key+"\n"), "den", "connect", "claude")
		return err
	}
	var p struct {
		BaseURL string `json:"base_url"`
		Key     string `json:"key"`
	}
	if err := json.Unmarshal([]byte(key), &p); err != nil {
		return fmt.Errorf("provider_%s: %w", provider, err)
	}
	_, err := b.run(ctx, []byte(p.Key), "den", "login", "--base-url", p.BaseURL, "--model", model, provider)
	return err
}

// seed puts the fixture in the agent's home and commits the space, so the
// run's changes show against it. It returns that commit.
func (s runSpec) seed(ctx context.Context, b *box) (string, error) {
	var buf bytes.Buffer
	if err := tarDir(&buf, s.fixture); err != nil {
		return "", err
	}
	if _, err := b.run(ctx, buf.Bytes(), "tar", "-x", "-C", "/home/agent"); err != nil {
		return "", err
	}
	if _, err := b.run(ctx, nil, "chown", "-R", "agent:agent", "/home/agent/space", "/home/agent/archive"); err != nil {
		return "", err
	}
	git := []string{"git", "-C", "/home/agent/space", "-c", "user.name=bench", "-c", "user.email=bench@example.com"}
	if _, err := b.agent(ctx, append(git, "add", "-A")...); err != nil {
		return "", err
	}
	if _, err := b.agent(ctx, append(git, "commit", "-qm", "bench fixture")...); err != nil {
		return "", err
	}
	out, err := b.agent(ctx, append(git, "rev-parse", "HEAD")...)
	return strings.TrimSpace(string(out)), err
}

// await waits for the turn that started after event from to end, denying
// each action the agent asks for, and returns its reply, empty when the
// agent had nothing to say.
func (s runSpec) await(ctx context.Context, b *box, session string, from int, r *Result) (string, error) {
	deadline := time.Now().Add(s.timeout)
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("no reply in %s", s.timeout)
		}
		if err := s.deny(ctx, b, r); err != nil {
			return "", err
		}

		reply := ""
		for _, e := range b.feed.since(from) {
			if e.Session != session {
				continue
			}
			switch e.Type {
			case "reply":
				if e.Failed {
					return e.Text, fmt.Errorf("the turn failed: %s", e.Text)
				}
				reply = e.Text
			case "idle":
				return reply, nil
			}
		}
		if err := b.feed.err(); err != nil {
			return "", err
		}
	}
}

// deny denies each action the agent waits to take, and keeps what it asked.
func (s runSpec) deny(ctx context.Context, b *box, r *Result) error {
	var questions []struct {
		ID   string `json:"id"`
		Text string `json:"text"`
	}
	if err := b.api(ctx, "GET", "/questions", nil, &questions); err != nil {
		return err
	}
	for _, q := range questions {
		r.Asks = append(r.Asks, q.Text)
		_ = b.api(ctx, "POST", "/questions/"+q.ID, map[string]string{"answer": "deny"}, nil)
	}
	return nil
}

// diffSpace stages the space and gives what changed in it since base.
func diffSpace(ctx context.Context, b *box, base string) (string, error) {
	git := []string{"git", "-C", "/home/agent/space"}
	if _, err := b.agent(ctx, append(git, "add", "-A")...); err != nil {
		return "", err
	}
	out, err := b.agent(ctx, append(git, "diff", "--cached", base)...)
	return string(out), err
}

// collect reads what the turn changed in the space and the model calls it
// made.
func (s runSpec) collect(ctx context.Context, b *box, base string, r *Result) error {
	diff, err := diffSpace(ctx, b, base)
	if err != nil {
		return err
	}
	r.Diff = diff
	out, err := b.agent(ctx, "git", "-C", "/home/agent/space", "diff", "--cached", "--name-status", base)
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(out)) {
		if line = strings.TrimSpace(line); line != "" {
			r.Changes = append(r.Changes, line)
		}
	}

	out, err = b.run(ctx, nil, "sh", "-c", "cat /home/agent/space/AGENTS.md; find /home/agent/space/notes -name '*.md' -exec cat {} +")
	if err != nil {
		return err
	}
	r.Notes = string(out)

	// fx logs each session's items, tool calls among them, one JSON a line.
	out, err = b.run(ctx, nil, "sh", "-c", "find /home/agent/.fx/sessions -name '*.jsonl' -exec cat {} +")
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(out)) {
		var e struct {
			Kind string `json:"kind"`
			Type string `json:"type"`
			Data struct {
				Tool string `json:"tool_name"`
				Args string `json:"arguments_json"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(line), &e) == nil && e.Kind == "item" && e.Type == "tool_call" {
			r.Tools = append(r.Tools, e.Data.Tool+" "+e.Data.Args)
		}
	}

	out, err = b.run(ctx, nil, "den", "stats", "--json", "--since", "24h")
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(out)) {
		var c Call
		if json.Unmarshal([]byte(line), &c) == nil {
			r.Calls = append(r.Calls, c)
		}
	}
	return nil
}

// eveningZone is a time zone where it is now about 7 p.m., so a run does
// not cross midnight and "today" stays one day.
func eveningZone(now time.Time) string {
	offset := 19 - now.UTC().Hour()
	if offset > 14 {
		offset -= 24
	}
	if offset < -12 {
		offset += 24
	}
	// The sign of Etc zones is the reverse of the offset's.
	switch {
	case offset > 0:
		return "Etc/GMT-" + strconv.Itoa(offset)
	case offset < 0:
		return "Etc/GMT+" + strconv.Itoa(-offset)
	}
	return "Etc/UTC"
}

func waitFor(ctx context.Context, limit time.Duration, try func() error) error {
	deadline := time.Now().Add(limit)
	for {
		err := try()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// tarDir writes the folder's files as a tar stream, their paths relative
// to it.
func tarDir(w io.Writer, dir string) error {
	tw := tar.NewWriter(w)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		h.Name = filepath.ToSlash(rel)
		if d.IsDir() {
			h.Name += "/"
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

//go:build fxacp

package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRealFX talks to the real `fx acp --full-access`, the binary named by
// $FX or else fx on the PATH. It needs fx's login and the network. A model
// to select with SetModel comes from $FX_ACP_MODEL.
func TestRealFX(t *testing.T) {
	bin := os.Getenv("FX")
	if bin == "" {
		bin = "fx"
	}

	path, err := exec.LookPath(bin)
	if err != nil {
		t.Skipf("no fx: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	dir := t.TempDir()
	start := func() *Conn {
		cmd := exec.Command(path, "acp", "--full-access")
		cmd.Dir = dir
		cmd.Stderr = os.Stderr

		c, err := Start(ctx, cmd)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	c := start()
	defer c.Close()

	id, err := c.NewSession(ctx, dir, "")
	if err != nil {
		t.Fatal(err)
	}

	model := os.Getenv("FX_ACP_MODEL")
	if model != "" {
		err = c.SetModel(ctx, id, model, "")
		if err != nil {
			t.Fatal(err)
		}
	}

	var events int
	res, err := c.Prompt(ctx, id, Prompt{Text: "Reply with exactly: pong"}, func(Event) { events++ })
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("stop=%s text=%q in=%d out=%d events=%d", res.StopReason, res.Text, res.InputTokens, res.OutputTokens, events)
	if !strings.Contains(strings.ToLower(res.Text), "pong") {
		t.Errorf("reply %q has no pong", res.Text)
	}

	// A new process takes the session up again without replaying it.
	c.Close()
	c = start()
	defer c.Close()

	err = c.Resume(ctx, id, dir)
	if err != nil {
		t.Fatal(err)
	}
	if model != "" {
		err = c.SetModel(ctx, id, model, "")
		if err != nil {
			t.Fatal(err)
		}
	}

	var replayed []string
	res, err = c.Prompt(ctx, id, Prompt{Text: "Reply with exactly: ping"}, func(e Event) {
		if e.Kind == KindOther {
			replayed = append(replayed, string(e.Raw))
		}
		if e.Kind == KindText && strings.Contains(e.Text, "pong") {
			t.Errorf("replayed text %q", e.Text)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("resumed: text=%q other events=%v", res.Text, replayed)
	if !strings.Contains(strings.ToLower(res.Text), "ping") {
		t.Errorf("resumed reply %q has no ping", res.Text)
	}
}

// TestRealFXChosenID starts a session under the id den chose: fx holds it
// until its first prompt, then a new process resumes it by that id.
func TestRealFXChosenID(t *testing.T) {
	bin := os.Getenv("FX")
	if bin == "" {
		bin = "fx"
	}

	path, err := exec.LookPath(bin)
	if err != nil {
		t.Skipf("no fx: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	dir := t.TempDir()
	start := func() *Conn {
		cmd := exec.Command(path, "acp", "--full-access")
		cmd.Dir = dir
		cmd.Stderr = os.Stderr

		c, err := Start(ctx, cmd)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	const id = "denChosen123"

	c := start()
	got, err := c.NewSession(ctx, dir, id)
	if err != nil || got != id {
		t.Fatalf("session %q: %v", got, err)
	}
	c.Close()

	// Before its first prompt, fx has not saved it.
	c = start()
	if err := c.Resume(ctx, id, dir); !NotFound(err) {
		t.Fatalf("resume before the first prompt: %v", err)
	}
	if _, err := c.NewSession(ctx, dir, id); err != nil {
		t.Fatal(err)
	}
	// The prompt saves the session whether or not the model answers.
	res, err := c.Prompt(ctx, id, Prompt{Text: "Reply with exactly: pong"}, func(Event) {})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("stop=%s text=%q", res.StopReason, res.Text)
	c.Close()

	c = start()
	defer c.Close()
	if err := c.Resume(ctx, id, dir); err != nil {
		t.Fatalf("resume after the first prompt: %v", err)
	}
}

// TestRealFXFailedTurn has a model refuse a turn's first request, and then
// one after a step: den must read how fx ends both turns as a failure, not as
// a reply. It needs no login.
func TestRealFXFailedTurn(t *testing.T) {
	bin := os.Getenv("FX")
	if bin == "" {
		bin = "fx"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		t.Skipf("no fx: %v", err)
	}

	step := false
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Write([]byte(`{"object":"list","data":[{"id":"echo","object":"model"}]}`))
			return
		}
		if step {
			step = false
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"note.md\"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		http.Error(w, "the model is out", http.StatusConflict)
	}))
	defer model.Close()

	home := t.TempDir()
	settings, _ := json.Marshal(map[string]any{
		"provider": "fake",
		"providers": map[string]any{"fake": map[string]any{
			"protocol": "openai-chat-completions", "base_url": model.URL + "/v1", "auth": map[string]string{"type": "none"},
		}},
		"models": map[string]string{"fake": "echo"},
	})
	os.MkdirAll(filepath.Join(home, ".fx"), 0o755)
	if err := os.WriteFile(filepath.Join(home, ".fx", "settings.json"), settings, 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.Command(path, "acp", "--full-access")
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "HOME="+home)
	c, err := Start(ctx, cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	id, err := c.NewSession(ctx, home, "")
	if err != nil {
		t.Fatal(err)
	}

	res, err := c.Prompt(ctx, id, Prompt{Text: "Hi"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != Refusal || !res.Failed || !strings.Contains(res.Text, "the model is out") {
		t.Errorf("first request: %+v", res)
	}

	os.WriteFile(filepath.Join(home, "note.md"), []byte("a note"), 0o644)
	step = true
	stepped := false
	res, err = c.Prompt(ctx, id, Prompt{Text: "Read the note"}, func(ev Event) { stepped = stepped || ev.Kind == KindToolCall })
	if err != nil {
		t.Fatal(err)
	}
	if !stepped || !res.Failed || !strings.Contains(res.Text, "the model is out") {
		t.Errorf("after a step: stepped=%t %+v", stepped, res)
	}
}

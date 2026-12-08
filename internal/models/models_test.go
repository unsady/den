package models

import (
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unsady/den/internal/config"
)

func TestProtectMovesTheKeyAndProxies(t *testing.T) {
	var got *http.Request
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		if wait := r.URL.Query().Get("wait"); wait != "" {
			w.Header().Set("Retry-After", wait)
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Write([]byte("data: hi\n\n"))
		if strings.Contains(r.URL.RawQuery, "usage") {
			w.Write([]byte(`data: {"choices":[],"usage":{"prompt_tokens":38211,"completion_tokens":5}}` + "\n\n"))
		}
	}))
	defer upstream.Close()

	root := t.TempDir()
	home := filepath.Join(root, "agent", ".fx")
	os.MkdirAll(filepath.Join(home, "provider-keys"), 0o700)
	os.MkdirAll(filepath.Join(home, "sessions", "v2"), 0o700)
	settings := `{"providers":{"go":{"protocol":"openai-chat-completions","base_url":"` + upstream.URL + `/openai/v1","auth":{"type":"bearer","env":"GO_KEY"},"models_dev":"go"},"local":{"protocol":"openai-chat-completions","base_url":"http://localhost:11434/v1","auth":{"type":"none"}}},"provider":"go"}`
	os.WriteFile(filepath.Join(home, "settings.json"), []byte(settings), 0o600)
	os.WriteFile(filepath.Join(home, "provider-keys", "go"), []byte("sk-real\n"), 0o600)

	cfg := config.Config{State: filepath.Join(root, "state"), Secrets: filepath.Join(root, "secrets"), Sessions: filepath.Join(home, "sessions", "v2")}
	m := New(cfg)
	m.transport = upstream.Client().Transport
	m.Protect()

	if _, err := os.Stat(filepath.Join(home, "provider-keys", "go")); !os.IsNotExist(err) {
		t.Fatal("the key is still in the agent's profile")
	}
	data, _ := os.ReadFile(filepath.Join(home, "settings.json"))
	var after struct {
		Provider  string
		Providers map[string]struct {
			BaseURL   string `json:"base_url"`
			Auth      map[string]string
			ModelsDev string `json:"models_dev"`
		}
	}
	if err := json.Unmarshal(data, &after); err != nil {
		t.Fatal(err)
	}
	p := after.Providers["go"]
	if p.BaseURL != "http://"+Proxy+"/go" || p.Auth["type"] != "none" || p.ModelsDev != "go" || after.Provider != "go" {
		t.Fatalf("settings: %s", data)
	}
	if after.Providers["local"].BaseURL != "http://localhost:11434/v1" {
		t.Fatalf("changed the local provider: %s", data)
	}

	proxy := httptest.NewServer(m)
	defer proxy.Close()
	req, _ := http.NewRequest(http.MethodPost, proxy.URL+"/go/chat/completions?x=1", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer agent")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "data: hi\n\n" || got.URL.Path != "/openai/v1/chat/completions" || got.URL.RawQuery != "x=1" || got.Header.Get("Authorization") != "Bearer sk-real" {
		t.Fatalf("proxied %q to %s?%s with %q", body, got.URL.Path, got.URL.RawQuery, got.Header.Get("Authorization"))
	}

	// The proxy notes the prompt size the provider reports.
	start := time.Now().Add(-time.Millisecond)
	resp, err = http.Post(proxy.URL+"/go/chat/completions?usage=1", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	if in := lastIn(m, start); in != 38211 {
		t.Fatalf("prompt %d", in)
	}

	// A rate limit fx would wait out for hours ends the turn instead.
	for wait, want := range map[string]int{"30": http.StatusTooManyRequests, "85148": http.StatusPaymentRequired} {
		resp, err := http.Post(proxy.URL+"/go/chat/completions?wait="+wait, "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("Retry-After %s: %d, want %d", wait, resp.StatusCode, want)
		}
	}

	// A second pass finds nothing to move.
	m.Protect()
	if resp, _ := http.Get(proxy.URL + "/nope/x"); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("unknown provider: %d", resp.StatusCode)
	}
}

func TestConversationIsStableAcrossTurns(t *testing.T) {
	first := conversation([]byte(`{"messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"}]}`))
	later := conversation([]byte(`{"messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"},{"role":"assistant","content":"yo"},{"role":"user","content":"more"}]}`))
	other := conversation([]byte(`{"messages":[{"role":"system","content":"s"},{"role":"user","content":"bye"}]}`))
	if first != later || first == other || !strings.HasPrefix(first, "den-") {
		t.Fatalf("%s %s %s", first, later, other)
	}

	// fx opens with several system messages, the same in every
	// conversation.
	one := conversation([]byte(`{"messages":[{"role":"system","content":"s"},{"role":"system","content":"agents"},{"role":"user","content":"hi"}]}`))
	two := conversation([]byte(`{"messages":[{"role":"system","content":"s"},{"role":"system","content":"agents"},{"role":"user","content":"bye"}]}`))
	if one == two {
		t.Fatal("two conversations share a name")
	}
}

func TestLogin(t *testing.T) {
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"opencode":{"api":"https://opencode.ai/inference/openai/v1","models":{}},"zen":{"api":"https://zen.example/v1","models":{"glm-5":{},"beam-free":{}}},"bare":{"models":{}},"anthropic":{"models":{"claude-sonnet-5-5":{}}}}`))
	}))
	defer catalog.Close()
	catalogURL = catalog.URL

	root := t.TempDir()
	home := filepath.Join(root, "agent", ".fx")
	os.MkdirAll(filepath.Join(home, "provider-keys"), 0o700)
	os.WriteFile(filepath.Join(home, "settings.json"), []byte(`{"yolo_acknowledged":true,"providers":{"opencode-go":{"protocol":"openai-chat-completions","base_url":"http://127.0.0.1:4100/opencode-go","auth":{"type":"none"}}},"models":{"opencode-go":"x"},"provider":"opencode-go"}`), 0o600)
	os.WriteFile(filepath.Join(home, "provider-keys", "opencode"), []byte("old"), 0o600)
	cfg := config.Config{State: filepath.Join(root, "state"), Secrets: filepath.Join(root, "secrets"), Sessions: filepath.Join(home, "sessions", "v2")}
	m := New(cfg)

	if err := m.Login("opencode", "", " sk-zen\n", "kimi-k2.6"); err != nil {
		t.Fatal(err)
	}
	p, err := m.load("opencode")
	if err != nil || p.BaseURL != "https://opencode.ai/inference/openai/v1" || p.Key != "sk-zen" {
		t.Fatalf("secret: %+v %v", p, err)
	}
	data, _ := os.ReadFile(filepath.Join(home, "settings.json"))
	for _, want := range []string{`"yolo_acknowledged":true`, `"opencode-go":"x"`, `"opencode":"kimi-k2.6"`, `"provider":"opencode"`, `"base_url":"http://127.0.0.1:4100/opencode"`, `"models_dev":"opencode"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("settings lack %s: %s", want, data)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "provider-keys", "opencode")); !os.IsNotExist(err) {
		t.Error("left fx's own copy of the key")
	}

	// A provider added without a model gets one of its own for fx, and the
	// default stays.
	if err := m.Login("zen", "", "k", ""); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(filepath.Join(home, "settings.json"))
	if !strings.Contains(string(data), `"zen":"beam-free"`) || !strings.Contains(string(data), `"provider":"opencode"`) {
		t.Fatalf("settings after zen: %s", data)
	}

	if err := m.Login("bare", "", "k", ""); err == nil || !strings.Contains(err.Error(), "--base-url") {
		t.Fatalf("no address: %v", err)
	}
	// Anthropic's own API is not OpenAI's; den knows its compatible one.
	if err := m.Login("anthropic", "", "sk-ant", "claude-sonnet-5-5"); err != nil {
		t.Fatal(err)
	}
	if p, _ := m.load("anthropic"); p.BaseURL != "https://api.anthropic.com/v1" {
		t.Fatalf("anthropic at %q", p.BaseURL)
	}
	if err := m.Login("plain", "http://example.com/v1", "k", ""); err == nil {
		t.Fatal("took an http address")
	}

	// Without settings, den writes the first.
	os.Remove(filepath.Join(home, "settings.json"))
	if err := m.Login("own", "https://api.example.com/v1", "k", "m1"); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(home, "settings.json")); !strings.Contains(string(data), `"provider":"own"`) {
		t.Fatalf("new settings: %s", data)
	}
}

func TestCodexGetsTheRealToken(t *testing.T) {
	var got *http.Request
	chatgpt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Write([]byte(`{"usage":{"input_tokens":1234}}`))
	}))
	defer chatgpt.Close()

	root := t.TempDir()
	cfg := config.Config{State: filepath.Join(root, "state"), Secrets: filepath.Join(root, "secrets"), Sessions: filepath.Join(root, "agent", ".fx", "sessions", "v2")}
	os.MkdirAll(cfg.Secrets, 0o700)
	os.WriteFile(filepath.Join(cfg.Secrets, "codex"), []byte(`{"access_token":"real","refresh_token":"r","expiry":"2100-01-01T00:00:00Z","account_id":"acct-1"}`), 0o600)
	m := New(cfg)
	m.chatgpt = chatgpt.URL + "/backend-api/codex"
	proxy := httptest.NewServer(m)
	defer proxy.Close()

	start := time.Now()
	req, _ := http.NewRequest(http.MethodPost, proxy.URL+"/codex/responses", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer den")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	if got.URL.Path != "/backend-api/codex/responses" || got.Header.Get("Authorization") != "Bearer real" || got.Header.Get("chatgpt-account-id") != "acct-1" {
		t.Fatalf("sent %s with %q, account %q", got.URL.Path, got.Header.Get("Authorization"), got.Header.Get("chatgpt-account-id"))
	}
	if in := lastIn(m, start); in != 1234 {
		t.Fatalf("prompt %d", in)
	}

	// fx's refresh gets a stand-in that names the account.
	resp, _ = http.Post(proxy.URL+"/codex-auth/oauth/token", "application/json", strings.NewReader(`{}`))
	var body struct {
		Access string `json:"access_token"`
	}
	json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	payload, _ := base64.RawURLEncoding.DecodeString(strings.Split(body.Access, ".")[1])
	if !strings.Contains(string(payload), `"chatgpt_account_id":"acct-1"`) {
		t.Fatalf("stand-in %s", payload)
	}

	// The token reaches only Codex's responses and models.
	for path, want := range map[string]int{"/codex/wham/tasks": 404, "/codex/../wham/tasks": 400, "/codex/responses/%2e%2e/x": 400} {
		req, _ := http.NewRequest(http.MethodGet, proxy.URL+path, nil)
		req.URL.Opaque = path
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, resp.StatusCode, want)
		}
	}
}

func TestDefaultKeepsAChosenModel(t *testing.T) {
	home := filepath.Join(t.TempDir(), "agent", ".fx")
	os.MkdirAll(home, 0o700)
	os.WriteFile(filepath.Join(home, "settings.json"), []byte(`{"provider":"opencode-go","models":{"opencode-go":"x"}}`), 0o600)
	m := New(config.Config{State: t.TempDir(), Sessions: filepath.Join(home, "sessions", "v2")})

	asked := 0
	offered := func() ([]string, error) { asked++; return []string{"gpt-a", "gpt-b"}, nil }
	if err := m.Default("codex", offered); err != nil {
		t.Fatal(err)
	}
	m.Default("codex", offered)
	data, _ := os.ReadFile(filepath.Join(home, "settings.json"))
	if asked != 1 || !strings.Contains(string(data), `"codex":"gpt-a"`) || !strings.Contains(string(data), `"provider":"opencode-go"`) {
		t.Fatalf("asked %d, settings %s", asked, data)
	}
}

func TestDefaultMakesTheFirstProviderFxs(t *testing.T) {
	home := filepath.Join(t.TempDir(), "agent", ".fx")
	os.MkdirAll(home, 0o700)
	m := New(config.Config{State: t.TempDir(), Sessions: filepath.Join(home, "sessions", "v2")})

	if err := m.Default("codex", func() ([]string, error) { return []string{"gpt-a"}, nil }); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(home, "settings.json"))
	if !strings.Contains(string(data), `"provider":"codex"`) {
		t.Fatalf("settings %s", data)
	}
}

func TestProxyMeasuresCalls(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "zipped") {
			// gzip with no Content-Encoding, as some providers send errors.
			w.WriteHeader(http.StatusForbidden)
			z := gzip.NewWriter(w)
			z.Write([]byte(`{"error":{"message":"forbidden"}}`))
			z.Close()
			return
		}
		if strings.Contains(r.URL.RawQuery, "fail") {
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":{"message":"slow down"}}`))
			return
		}
		flush := w.(http.Flusher)
		w.Write([]byte(`data: {"choices":[{"delta":{"role":"assistant","content":""}}]}` + "\n\n"))
		flush.Flush()
		time.Sleep(150 * time.Millisecond)
		w.Write([]byte(`data: {"choices":[{"delta":{"content":"Hi"}}]}` + "\n\n"))
		flush.Flush()
		time.Sleep(250 * time.Millisecond)
		w.Write([]byte(`data: {"choices":[],"usage":{"prompt_tokens":900,"completion_tokens":42}}` + "\n\n"))
	}))
	defer upstream.Close()

	root := t.TempDir()
	cfg := config.Config{State: filepath.Join(root, "state"), Secrets: filepath.Join(root, "secrets"), Sessions: filepath.Join(root, "agent", ".fx", "sessions", "v2")}
	os.MkdirAll(cfg.State, 0o700)
	os.MkdirAll(cfg.Secrets, 0o700)
	os.WriteFile(filepath.Join(cfg.Secrets, "provider_go"), []byte(`{"base_url":"`+upstream.URL+`/v1","key":"k"}`), 0o600)
	m := New(cfg)
	m.transport = upstream.Client().Transport
	proxy := httptest.NewServer(m)
	defer proxy.Close()

	var zipped string
	for _, q := range []string{"", "?fail=1", "?zipped=1", "?whole=1"} {
		body := `{"model":"flash","stream":true,"messages":[]}`
		if q == "?whole=1" {
			body = `{"model":"flash","messages":[]}`
		}
		resp, err := http.Post(proxy.URL+"/go/chat/completions"+q, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		answer, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if q == "?zipped=1" {
			zipped = string(answer)
		}
	}
	if zipped != `{"error":{"message":"forbidden"}}` {
		t.Fatalf("fx got %q", zipped)
	}
	http.Get(proxy.URL + "/go/models")

	calls := m.Calls(time.Now().Add(-time.Minute))
	if len(calls) != 4 {
		t.Fatalf("calls %+v", calls)
	}
	// An answer that does not stream has no first token or speed.
	if whole := calls[3]; whole.First != 0 || whole.Gap != 0 || whole.Out != 42 {
		t.Fatalf("whole %+v", whole)
	}
	if calls[2].Error != `{"error":{"message":"forbidden"}}` {
		t.Fatalf("zipped %+v", calls[2])
	}
	ok, failed := calls[0], calls[1]
	if ok.Provider != "go" || ok.Model != "flash" || ok.Status != 200 || ok.In != 900 || ok.Out != 42 {
		t.Fatalf("call %+v", ok)
	}
	if ok.First < 140 || ok.Gap < 240 || ok.Total < ok.First+ok.Gap {
		t.Fatalf("timings %+v", ok)
	}
	if failed.Status != 429 || !strings.Contains(failed.Error, "slow down") || failed.First != 0 {
		t.Fatalf("failed %+v", failed)
	}

	// The calls outlive a restart.
	if again := New(cfg).Calls(time.Now().Add(-time.Minute)); len(again) != 4 || again[0].Out != 42 {
		t.Fatalf("after restart %+v", again)
	}
}

func TestMeterTakesCodexWholeUsage(t *testing.T) {
	home := filepath.Join(t.TempDir(), "agent", ".fx")
	os.MkdirAll(home, 0o700)
	m := New(config.Config{Sessions: filepath.Join(home, "sessions", "v2"), State: t.TempDir()})

	stream := `data: {"type":"response.created","response":{"usage":null,"tool_usage":{"image_gen":{"input_tokens":0,"output_tokens":0}}}}` + "\n\n" +
		`data: {"type":"response.output_text.delta","delta":"pong"}` + "\n\n" +
		`data: {"type":"response.completed","response":{"usage":{"input_tokens":5200,"output_tokens":40,"attribution":{"items":{"a":{"input_tokens":5},"b":{"input_tokens":0}}}}}}` + "\n\n"
	start := time.Now()
	body := m.measure(io.NopCloser(strings.NewReader(stream)), start, "codex", asked{Model: "gpt", Stream: true}, 200)
	io.Copy(io.Discard, body)
	body.Close()

	if got := lastIn(m, start); got != 5200 {
		t.Fatalf("prompt %d, want 5200", got)
	}
}

func TestMeteredWriterMeasuresAStream(t *testing.T) {
	m := New(config.Config{State: t.TempDir()})

	rec := httptest.NewRecorder()
	w := &metered{ResponseWriter: rec, meter: m.measure(nil, time.Now(), "claude", asked{Model: "haiku", Stream: true}, http.StatusOK)}
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`data: {"choices":[{"delta":{"content":"pong"}}]}` + "\n\n"))
	w.Flush()
	w.Write([]byte(`data: {"choices":[],"usage":{"prompt_tokens":900,"completion_tokens":40}}` + "\n\n"))
	w.meter.finish()

	calls := m.Calls(time.Time{})
	if len(calls) != 1 {
		t.Fatalf("%d calls, want 1", len(calls))
	}
	c := calls[0]
	if c.Provider != "claude" || c.Model != "haiku" || c.Status != 200 || c.In != 900 || c.Out != 40 {
		t.Fatalf("call %+v", c)
	}
	if !rec.Flushed {
		t.Fatal("Flush did not reach the writer")
	}
}

func TestGrokGetsTheRealToken(t *testing.T) {
	var got []*http.Request
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r)
		if strings.HasSuffix(r.URL.Path, "/grok/v1/models") {
			w.Write([]byte(`{"data":[{"id":"grok-4.7","context_window":256000,"reasoning_efforts":[{"value":"high"},{"value":"low"}]}]}`))
			return
		}
		w.Write([]byte(`{"usage":{"input_tokens":77}}`))
	}))
	defer upstream.Close()

	root := t.TempDir()
	cfg := config.Config{State: root, Secrets: filepath.Join(root, "secrets"), Sessions: filepath.Join(root, "agent", ".fx", "sessions", "v2")}
	os.MkdirAll(cfg.Secrets, 0o700)
	os.WriteFile(filepath.Join(cfg.Secrets, "grok"), []byte(`{"access_token":"real","refresh_token":"r","expiry":"2100-01-01T00:00:00Z","account_id":"user-1"}`), 0o600)
	releases := 0
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		releases++
		w.Write([]byte("1.0.13\n"))
	}))
	defer release.Close()

	m := New(cfg)
	m.grokAPI = upstream.URL + "/grok/v1"
	m.xaiAPI = upstream.URL + "/xai/v1"
	m.grokRelease = release.URL
	proxy := httptest.NewServer(m)
	defer proxy.Close()

	for _, path := range []string{"/grok/responses", "/grok/models", "/grok/language-models"} {
		req, _ := http.NewRequest(http.MethodPost, proxy.URL+path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer den")
		// fx says which Grok CLI it is; den's own requests do not.
		if path == "/grok/models" {
			req.Header.Set("x-grok-client-version", "1.0.50")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	want := []string{"/grok/v1/responses", "/grok/v1/models", "/xai/v1/language-models"}
	for i, r := range got {
		if r.URL.Path != want[i] || r.Header.Get("Authorization") != "Bearer real" {
			t.Fatalf("sent %s with %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		// The subscription's API gets the headers that go with its token.
		subscription := r.Header.Get("X-XAI-Token-Auth") == "xai-grok-cli" && r.Header.Get("x-authenticateresponse") == "authenticate-response"
		if subscription != strings.HasPrefix(r.URL.Path, "/grok/") {
			t.Fatalf("sent %s with headers %v", r.URL.Path, r.Header)
		}
	}
	// The subscription's API hears which Grok CLI sent each request: fx's
	// own version, or the current one den learned once.
	if v := got[0].Header.Get("x-grok-client-version"); v != "1.0.13" {
		t.Fatalf("den's request said version %q", v)
	}
	if v := got[1].Header.Get("x-grok-client-version"); v != "1.0.50" {
		t.Fatalf("fx's request said version %q", v)
	}
	if releases != 1 {
		t.Fatalf("asked for the version %d times", releases)
	}

	// den keeps the models' effort levels and windows from the list.
	if levels := Efforts(cfg, "grok", "grok-4.7"); len(levels) != 2 || levels[0] != "high" || Window(cfg, "grok", "grok-4.7") != 256000 {
		t.Fatalf("efforts %v, window %d", levels, Window(cfg, "grok", "grok-4.7"))
	}

	// The token reaches nothing else.
	resp, _ := http.Get(proxy.URL + "/grok/files")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || len(got) != 3 {
		t.Fatalf("other path %d", resp.StatusCode)
	}

	// fx's own sign-in calls get the stand-in and the real account.
	resp, _ = http.Post(proxy.URL+"/grok-auth/oauth2/token", "application/x-www-form-urlencoded", strings.NewReader("grant_type=refresh_token"))
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(data), `"access_token":"den"`) || strings.Contains(string(data), "real") {
		t.Fatalf("refresh %s", data)
	}
	resp, _ = http.Get(proxy.URL + "/grok-auth/oauth2/userinfo")
	data, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(data), `"sub":"user-1"`) {
		t.Fatalf("userinfo %s", data)
	}
}

// lastIn is the prompt size of the latest call since a time, 0 without one.
func lastIn(m *Models, since time.Time) int {
	calls := m.Calls(since)
	if len(calls) == 0 {
		return 0
	}
	return calls[len(calls)-1].In
}

func TestClaudeConversationIsTheSession(t *testing.T) {
	ask := func(session, body string) string {
		r := httptest.NewRequest(http.MethodPost, "/claude/chat/completions", strings.NewReader(body))
		if session != "" {
			r.Header.Set("X-Den-Session", session)
		}
		return claudeConversation(r, []byte(body))
	}
	hi := `{"messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"}]}`
	task := `{"messages":[{"role":"system","content":"s"},{"role":"user","content":"look it up"}]}`
	later := `{"messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"},{"role":"assistant","content":"yo"},{"role":"user","content":"more"}]}`
	if ask("a", hi) == ask("b", hi) {
		t.Error("two sessions that open alike share a conversation")
	}
	if ask("a", hi) == ask("a", task) {
		t.Error("a session and its subagent share a conversation")
	}
	if ask("a", hi) != ask("a", later) {
		t.Error("a session's turns are not one conversation")
	}
	if ask("a", hi) != ask("a", `{"messages":[{"role":"system","content":"notes changed"},{"role":"user","content":"hi"}]}`) {
		t.Error("a session's conversation changed with its system messages")
	}
	if ask("", hi) != conversation([]byte(hi)) {
		t.Error("a request without a session is not named by its messages")
	}
}

func TestProxyToAnAddressWithoutPath(t *testing.T) {
	var path string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Write([]byte(`{"choices":[]}`))
	}))
	defer upstream.Close()

	root := t.TempDir()
	cfg := config.Config{State: filepath.Join(root, "state"), Secrets: filepath.Join(root, "secrets"), Sessions: filepath.Join(root, "agent", ".fx", "sessions", "v2")}
	os.MkdirAll(cfg.State, 0o700)
	os.MkdirAll(cfg.Secrets, 0o700)
	os.WriteFile(filepath.Join(cfg.Secrets, "provider_bare"), []byte(`{"base_url":"`+upstream.URL+`","key":"k"}`), 0o600)
	m := New(cfg)
	m.transport = upstream.Client().Transport
	proxy := httptest.NewServer(m)
	defer proxy.Close()

	resp, err := http.Post(proxy.URL+"/bare/chat/completions", "application/json", strings.NewReader(`{"model":"flash","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK || path != "/chat/completions" {
		t.Fatalf("status %d, provider got %q", resp.StatusCode, path)
	}
}

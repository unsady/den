package mapper

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// use sends the requests to srv in place of den's proxy.
func use(t *testing.T, srv *httptest.Server) {
	original := Proxy
	Proxy = srv.URL
	t.Cleanup(func() { Proxy = original })
}

// provider answers like an OpenAI-style API: the item's text decides the
// reply.
func provider(t *testing.T, calls *atomic.Int32) *httptest.Server {
	var once sync.Once
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role, Content string
			} `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Model != "cheap" || len(req.Messages) != 2 || !strings.HasPrefix(req.Messages[0].Content, "Classify.") {
			t.Errorf("request: %+v", req)
		}
		if !strings.HasPrefix(r.Header.Get("X-Opencode-Session"), "den-map-") {
			t.Errorf("session header %q", r.Header.Get("X-Opencode-Session"))
		}

		item := req.Messages[1].Content
		content := `{"kind":"fruit","reason":"It is sweet and grows on a tree in an orchard."}`
		switch {
		case strings.Contains(item, "flaky"):
			failed := false
			once.Do(func() { failed = true })
			if failed {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
		case strings.Contains(item, "fenced"):
			content = "Here it is:\n```json\n{\"kind\":\"veg\"}\n```"
		case strings.Contains(item, "prose"):
			content = "I cannot tell."
		case strings.Contains(item, "refused"):
			http.Error(w, "no such model", http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 5, "prompt_tokens_details": map[string]any{"cached_tokens": 80}, "opencode": map[string]any{"list_cost": 0.001}},
		})
	}))
}

func results(t *testing.T, path string) map[int]Result {
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int]Result{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var r Result
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		out[r.Line] = r
	}
	return out
}

func TestRun(t *testing.T) {
	var calls atomic.Int32
	srv := provider(t, &calls)
	defer srv.Close()
	use(t, srv)

	items := strings.Join([]string{
		`{"id": 7, "text": "apple"}`,
		`"fenced carrot"`,
		``,
		`{"id": "x", "text": "flaky pear"}`,
		`{"text": "prose"}`,
		`{"text": "refused"}`,
	}, "\n")
	out := filepath.Join(t.TempDir(), "items.out.jsonl")
	opts := Options{Provider: "p", Model: "cheap", Instructions: "Classify.", Workers: 3}

	sum, err := Run(context.Background(), opts, strings.NewReader(items), out)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Items != 5 || sum.Answered != 3 || sum.Failed != 2 {
		t.Errorf("summary %+v", sum)
	}
	if sum.Values["kind"]["fruit"] != 2 || sum.Values["kind"]["veg"] != 1 || sum.Values["reason"] != nil {
		t.Errorf("values %v", sum.Values)
	}

	got := results(t, out)
	if string(got[1].ID) != "7" || !strings.Contains(string(got[1].Answer), `"kind":"fruit"`) || got[1].Cached != 80 || got[1].Cost != 0.001 {
		t.Errorf("line 1: %+v", got[1])
	}
	if string(got[2].Answer) != `{"kind":"veg"}` {
		t.Errorf("fenced reply: %+v", got[2])
	}
	if string(got[4].ID) != `"x"` || got[4].Error != "" {
		t.Errorf("retried request: %+v", got[4])
	}
	if got[5].Error != "the reply is not JSON" || got[5].Text != "I cannot tell." {
		t.Errorf("prose reply: %+v", got[5])
	}
	if !strings.Contains(got[6].Error, "HTTP 400") {
		t.Errorf("refused request: %+v", got[6])
	}
	// The prose reply is asked three times, the refusal once.
	if n := calls.Load(); n != 1+1+2+3+1 {
		t.Errorf("%d calls", n)
	}

	// Resuming asks again only about the items that failed.
	calls.Store(0)
	sum, err = Run(context.Background(), Options{Provider: "p", Model: "cheap", Instructions: "Classify.", Resume: true}, strings.NewReader(items), out)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Kept != 3 || sum.Failed != 2 || calls.Load() != 4 {
		t.Errorf("resume: %+v after %d calls", sum, calls.Load())
	}
	lines := results(t, out)
	keys := make([]int, 0, len(lines))
	for k := range lines {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []int{1, 2, 4, 5, 6}) {
		t.Errorf("resumed output has lines %v", keys)
	}
}

func TestClaudeInstructionsAreCached(t *testing.T) {
	var system json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		system = req.Messages[0].Content
		w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}]}`))
	}))
	defer srv.Close()
	use(t, srv)

	out := filepath.Join(t.TempDir(), "out.jsonl")
	text := "Classify." + reply
	marked, _ := json.Marshal([]map[string]any{{"type": "text", "text": text, "cache_control": map[string]string{"type": "ephemeral"}}})
	plain, _ := json.Marshal(text)
	for model, want := range map[string][]byte{"claude-haiku-5-5": marked, "deepseek": plain} {
		if _, err := Run(context.Background(), Options{Provider: "p", Model: model, Instructions: "Classify."}, strings.NewReader(`"x"`), out); err != nil {
			t.Fatal(err)
		}
		var got, wanted any
		json.Unmarshal(system, &got)
		json.Unmarshal(want, &wanted)
		if fmt.Sprint(got) != fmt.Sprint(wanted) {
			t.Errorf("%s: system %s", model, system)
		}
	}
}

func TestProgress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(30 * time.Millisecond)
		w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}]}`))
	}))
	defer srv.Close()
	use(t, srv)

	var mu sync.Mutex
	var seen []Status
	report := func(s Status) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, s)
	}
	opts := Options{Provider: "p", Model: "m", Instructions: "x", Workers: 1, Progress: report, Every: 20 * time.Millisecond}
	if _, err := Run(context.Background(), opts, strings.NewReader("1\n2\n3\n4\n"), filepath.Join(t.TempDir(), "out.jsonl")); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 || seen[0].Total != 4 || seen[len(seen)-1].Done == 0 {
		t.Fatalf("progress %+v", seen)
	}
	for i := 1; i < len(seen); i++ {
		if seen[i].Done <= seen[i-1].Done {
			t.Errorf("progress repeats or goes back: %+v", seen)
		}
	}
}

func TestExtract(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":1}`:                       `{"a":1}`,
		"```json\n[1,2]\n```":           `[1,2]`,
		`Sure: {"a":{"b":2}} hope this`: `{"a":{"b":2}}`,
		`"just a string"`:               `"just a string"`,
		`no json here`:                  ``,
	} {
		if got := string(extract(in)); got != want {
			t.Errorf("extract(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResponses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model        string `json:"model"`
			Stream       bool   `json:"stream"`
			Store        bool   `json:"store"`
			Instructions string `json:"instructions"`
			CacheKey     string `json:"prompt_cache_key"`
			Input        []struct {
				Content []struct{ Text string } `json:"content"`
			} `json:"input"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != "/codex/responses" || req.Model != "luna" || !req.Stream || req.Store || !strings.HasPrefix(req.CacheKey, "den-map-") || !strings.HasPrefix(req.Instructions, "Classify.") || r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("request %+v, headers %v", req, r.Header)
		}
		if strings.Contains(req.Input[0].Content[0].Text, "broken") {
			fmt.Fprint(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"message\":\"overloaded\"}}}\n\n")
			return
		}
		fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"{\\\"kind\\\":\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"\\\"fruit\\\"}\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":50,\"input_tokens_details\":{\"cached_tokens\":40},\"output_tokens\":7}}}\n\n")
	}))
	defer srv.Close()
	use(t, srv)

	out := filepath.Join(t.TempDir(), "out.jsonl")
	opts := Options{Provider: "codex", Model: "luna", Instructions: "Classify."}
	sum, err := Run(context.Background(), opts, strings.NewReader("\"apple\"\n\"broken\"\n"), out)
	if err != nil {
		t.Fatal(err)
	}
	got := results(t, out)
	if string(got[1].Answer) != `{"kind":"fruit"}` || got[1].Input != 50 || got[1].Cached != 40 || got[1].Output != 7 {
		t.Errorf("answer %+v", got[1])
	}
	if got[2].Error != "codex: overloaded" || sum.Failed != 1 {
		t.Errorf("failure %+v, summary %+v", got[2], sum)
	}
}

func TestEffort(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Effort    *string `json:"reasoning_effort"`
			Reasoning *struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		got := "unset"
		switch {
		case req.Reasoning != nil:
			got = "responses:" + req.Reasoning.Effort
		case req.Effort != nil:
			got = "chat:" + *req.Effort
		}
		mu.Lock()
		seen = append(seen, got)
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/responses") {
			fmt.Fprint(w, "data: {\"type\":\"response.output_text.done\",\"text\":\"{}\"}\n\n")
			return
		}
		w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}]}`))
	}))
	defer srv.Close()
	use(t, srv)

	out := filepath.Join(t.TempDir(), "out.jsonl")
	for _, opts := range []Options{
		{Provider: "p", Effort: ""},
		{Provider: "p", Effort: "none"},
		{Provider: "codex"},
		{Provider: "codex", Effort: "medium"},
		{Provider: "grok"},
		{Provider: "grok", Effort: "high"},
	} {
		opts.Model, opts.Instructions = "m", "x"
		if _, err := Run(context.Background(), opts, strings.NewReader(`"a"`), out); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"unset", "chat:none", "responses:low", "responses:medium", "unset", "responses:high"}; !slices.Equal(seen, want) {
		t.Errorf("efforts %v, want %v", seen, want)
	}
}

func TestAsk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Instructions string `json:"instructions"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Instructions != "Name it." {
			t.Errorf("instructions %q", req.Instructions)
		}
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"compare-models\"}\n\n")
	}))
	defer srv.Close()
	use(t, srv)

	got, err := Ask(context.Background(), Options{Provider: "codex", Model: "luna", Instructions: "Name it."}, "compare two models")
	if err != nil || got != "compare-models" {
		t.Fatalf("Ask = %q, %v", got, err)
	}
}

func TestGrok(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != "/grok/responses" || req["model"] != "grok-4.5" || req["stream"] != true || req["store"] != false || req["instructions"] != "Classify."+reply {
			t.Errorf("request %s %v", r.URL.Path, req)
		}
		// Grok gets the fields fx sends it, and no Codex cache key.
		if _, ok := req["prompt_cache_key"]; ok {
			t.Errorf("request %v", req)
		}
		h := r.Header
		if h.Get("Accept") != "text/event-stream" || h.Get("x-grok-client-identifier") != "fx" || h.Get("x-grok-model-override") != "grok-4.5" || !strings.HasPrefix(h.Get("x-grok-conv-id"), "den-map-") {
			t.Errorf("headers %v", h)
		}
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"{\\\"kind\\\":\\\"fruit\\\"}\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":50,\"output_tokens\":7}}}\n\n")
	}))
	defer srv.Close()
	use(t, srv)

	out := filepath.Join(t.TempDir(), "out.jsonl")
	sum, err := Run(context.Background(), Options{Provider: "grok", Model: "grok-4.5", Instructions: "Classify."}, strings.NewReader(`"apple"`), out)
	if err != nil || sum.Answered != 1 {
		t.Fatalf("summary %+v, %v", sum, err)
	}
	if got := results(t, out); string(got[1].Answer) != `{"kind":"fruit"}` || got[1].Input != 50 {
		t.Errorf("answer %+v", got[1])
	}
}

func TestTypeSafe(t *testing.T) {
	questions := `{"verdict":{"type":"choice","criteria":{"apply":"fits","no":"does not"}}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model     string          `json:"model"`
			State     json.RawMessage `json:"state"`
			Questions json.RawMessage `json:"questions"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		// An object item stays an object, and a text item a string.
		state := string(req.State)
		if r.URL.Path != "/typesafe/systemone" || req.Model != "jev-latest" || string(req.Questions) != questions ||
			(state != `{"id":"a","text":"Go job"}` && state != `"plain"`) {
			t.Errorf("request %s %s %s %s", r.URL.Path, req.Model, req.State, req.Questions)
		}
		if r.Header.Get("X-Opencode-Session") != "" {
			t.Errorf("headers %v", r.Header)
		}
		fmt.Fprint(w, `{"model":"jev-1.14.0","answers":{"verdict":{"type":"choice","choice":"apply","confidence":0.9,"probabilities":{"apply":0.95,"no":0.05}}},"usage":{"input_tokens":1000,"output_tokens":3}}`)
	}))
	defer srv.Close()
	use(t, srv)

	out := filepath.Join(t.TempDir(), "out.jsonl")
	sum, err := Run(context.Background(), Options{Provider: "typesafe", Model: "jev-latest", Questions: json.RawMessage(questions)}, strings.NewReader("{\"id\":\"a\",\"text\":\"Go job\"}\n\"plain\"\n"), out)
	if err != nil || sum.Answered != 2 || sum.Values["verdict"]["apply"] != 2 || sum.Input != 2000 || sum.Cost < 0.00008 || sum.Cost > 0.000086 {
		t.Fatalf("summary %+v, %v", sum, err)
	}
	got := results(t, out)
	var answer map[string]struct {
		Choice     string  `json:"choice"`
		Confidence float64 `json:"confidence"`
	}
	if json.Unmarshal(got[1].Answer, &answer) != nil || answer["verdict"].Choice != "apply" || answer["verdict"].Confidence != 0.9 || string(got[1].ID) != `"a"` {
		t.Errorf("answer %+v", got[1])
	}
}

package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/filelock"
	"github.com/unsady/den/internal/fxsettings"
)

// TestMain runs the test binary as claude when a test asks for it.
func TestMain(m *testing.M) {
	if scenario := os.Getenv("DEN_FAKE_CLAUDE"); scenario != "" {
		fake(scenario)
		return
	}
	os.Exit(m.Run())
}

// fake plays claude in stream-json mode: it asks den's MCP endpoint for
// the tools when it starts and calls them as the scenario says, the way
// the recorded sessions do. What it gets is written to DEN_FAKE_LOG.
func fake(scenario string) {
	logFile, _ := os.OpenFile(os.Getenv("DEN_FAKE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	note := func(format string, args ...any) { fmt.Fprintf(logFile, format+"\n", args...) }
	note("start")

	var url, auth, sid string
	sid = randomHex(4)
	note("args %s", strings.Join(os.Args[1:], " "))
	for i, arg := range os.Args {
		if arg == "--resume" {
			sid = "resumed-" + os.Args[i+1]
			note("resume %s", os.Args[i+1])
		}
		if arg == "--system-prompt-file" {
			data, _ := os.ReadFile(os.Args[i+1])
			note("system %s", data)
		}
		if strings.Contains(arg, "Bearer") {
			note("secret in args")
		}
		if arg == "--mcp-config" {
			data, err := os.ReadFile(os.Args[i+1])
			if err != nil {
				note("mcp config: %v", err)
			}
			var cfg struct {
				McpServers struct {
					Den struct {
						URL     string            `json:"url"`
						Headers map[string]string `json:"headers"`
					} `json:"den"`
				} `json:"mcpServers"`
			}
			json.Unmarshal(data, &cfg)
			url, auth = cfg.McpServers.Den.URL, cfg.McpServers.Den.Headers["Authorization"]
		}
	}

	rpc := func(id int, method string, params any) json.RawMessage {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		req, _ := http.NewRequest("POST", url, bytes.NewReader(body))
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			note("mcp error %v", err)
			return nil
		}
		defer resp.Body.Close()
		var out struct {
			Result json.RawMessage `json:"result"`
			Error  *struct{ Message string }
		}
		json.NewDecoder(resp.Body).Decode(&out)
		if out.Error != nil {
			note("mcp error %s", out.Error.Message)
		}
		return out.Result
	}
	call := func(id int, toolUseID, name, args string) string {
		var arguments any
		json.Unmarshal([]byte(args), &arguments)
		result := rpc(id, "tools/call", map[string]any{"name": name, "arguments": arguments, "_meta": map[string]any{"claudecode/toolUseId": toolUseID}})
		var out struct {
			Content []struct{ Type, Text, MimeType string }
		}
		json.Unmarshal(result, &out)
		if len(out.Content) == 0 {
			return ""
		}
		note("mcp %s %s", toolUseID, out.Content[0].Text)
		for _, c := range out.Content[1:] {
			note("mcp %s %s %s", toolUseID, c.Type, c.MimeType)
		}
		return out.Content[0].Text
	}

	// The probe fails, as it does for den, and claude goes on.
	rpc(0, "server/discover", map[string]any{})
	rpc(1, "initialize", map[string]any{"protocolVersion": "2025-11-25"})
	var tools struct{ Tools []struct{ Name string } }
	json.Unmarshal(rpc(2, "tools/list", nil), &tools)
	var names []string
	for _, t := range tools.Tools {
		names = append(names, t.Name)
	}
	note("tools %s", strings.Join(names, ","))

	var mu sync.Mutex
	out := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		line, _ := json.Marshal(v)
		fmt.Printf("%s\n", line)
	}
	out(map[string]any{"type": "system", "subtype": "init", "session_id": sid})
	note("init %s", sid)
	stream := func(e map[string]any) { out(map[string]any{"type": "stream_event", "event": e}) }
	start := func() {
		stream(map[string]any{"type": "message_start", "message": map[string]any{"usage": map[string]int{"input_tokens": 2, "cache_creation_input_tokens": 10, "cache_read_input_tokens": 5, "output_tokens": 1}}})
	}
	block := func(i int, start map[string]any, deltas ...map[string]any) {
		stream(map[string]any{"type": "content_block_start", "index": i, "content_block": start})
		for _, d := range deltas {
			stream(map[string]any{"type": "content_block_delta", "index": i, "delta": d})
		}
		stream(map[string]any{"type": "content_block_stop", "index": i})
	}
	text := func(i int, parts ...string) {
		var deltas []map[string]any
		for _, p := range parts {
			deltas = append(deltas, map[string]any{"type": "text_delta", "text": p})
		}
		block(i, map[string]any{"type": "text", "text": ""}, deltas...)
	}
	use := func(i int, id string, parts ...string) {
		deltas := []map[string]any{{"type": "input_json_delta", "partial_json": ""}}
		for _, p := range parts {
			deltas = append(deltas, map[string]any{"type": "input_json_delta", "partial_json": p})
		}
		block(i, map[string]any{"type": "tool_use", "id": id, "name": "mcp__den__lookup", "input": map[string]any{}}, deltas...)
	}
	end := func(reason string) {
		stream(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": reason}, "usage": map[string]int{"input_tokens": 2, "cache_creation_input_tokens": 10, "cache_read_input_tokens": 5, "output_tokens": 7}})
		stream(map[string]any{"type": "message_stop"})
	}
	result := func(isError bool, text string) {
		out(map[string]any{"type": "result", "subtype": "success", "is_error": isError, "result": text,
			"modelUsage": map[string]any{"claude-sonnet-test": map[string]int{"contextWindow": 1000000, "outputTokens": 7}}})
	}

	turns := make(chan []byte, 8)
	go func() {
		in := bufio.NewReader(os.Stdin)
		for {
			line, err := in.ReadBytes('\n')
			if err != nil {
				os.Exit(0)
			}
			var msg struct{ Type string }
			json.Unmarshal(line, &msg)
			switch msg.Type {
			case "user":
				note("in %s", bytes.TrimSpace(line))
				turns <- line
			case "control_request":
				note("interrupt")
				out(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success"}})
			}
		}
	}()

	for line := range turns {
		if bytes.Contains(line, []byte(`"content":"/compact"`)) {
			out(map[string]any{"type": "system", "subtype": "status", "status": "compacting"})
			if scenario == "compact-hangs" {
				continue
			}
			out(map[string]any{"type": "system", "subtype": "compact_boundary"})
			result(scenario == "compact-fails", "")
			continue
		}
		switch scenario {
		case "text", "compact-fails", "compact-hangs":
			start()
			if bytes.Contains(line, []byte("slowly")) {
				// The reply stays unfinished until den ends claude.
				stream(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
				stream(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "Hel"}})
				continue
			}
			text(0, "Hel", "lo")
			end("end_turn")
			result(false, "Hello")
		case "error":
			result(true, "Not logged in · Please run /login")
		case "refusal":
			start()
			text(0, "Sure, ")
			end("refusal")
			result(true, "API Error: safeguards flagged this session")
		case "tool":
			start()
			use(0, "toolu_a", `{"key": `, `"alpha"}`)
			end("tool_use")
			got := call(3, "toolu_a", "lookup", `{"key":"alpha"}`)
			start()
			text(0, "Got: "+got)
			end("end_turn")
			result(false, "done")
		case "parallel":
			// Claude calls the tools one at a time, after the whole message.
			start()
			block(0, map[string]any{"type": "thinking", "thinking": ""}, map[string]any{"type": "thinking_delta", "thinking": "hmm"})
			use(1, "toolu_a", `{"key":"a"}`)
			use(2, "toolu_b", `{"key":"b"}`)
			end("tool_use")
			a := call(3, "toolu_a", "lookup", `{"key":"a"}`)
			b := call(4, "toolu_b", "lookup", `{"key":"b"}`)
			start()
			text(0, "A="+a+" B="+b)
			end("end_turn")
			result(false, "done")
		}
	}
}

// harness is den's side of the bridge behind a local server.
type harness struct {
	t   *testing.T
	c   *Claude
	srv *httptest.Server
	log string
	// session is the fx session the requests name, and from how many
	// messages they leave out.
	session string
	from    int
	model   string
	// owner is the den session the requests name, if any.
	owner string
}

func setup(t *testing.T, scenario string) *harness {
	t.Helper()
	c := withState(t)
	if err := c.Save("sk-ant-oat01-x"); err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, c: c, log: filepath.Join(t.TempDir(), "fake.log"), session: "conv", model: "sonnet"}
	c.bin = filepath.Join(t.TempDir(), "claude")
	script := fmt.Sprintf("#!/bin/sh\nDEN_FAKE_CLAUDE='%s' DEN_FAKE_LOG='%s' exec '%s' \"$@\"\n", scenario, h.log, exe)
	if err := os.WriteFile(c.bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/claude/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.Chat(w, r, body)
	})
	mux.HandleFunc("/claude-mcp/", func(w http.ResponseWriter, r *http.Request) {
		c.MCP(w, r, strings.TrimPrefix(r.URL.Path, "/claude-mcp/"))
	})
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	// Closing the server waits for the MCP calls that wait for fx.
	// The processes keep their conversations as they end, which must be
	// done before the state goes.
	t.Cleanup(func() {
		c.bridge.mu.Lock()
		var live []*session
		for _, s := range c.bridge.sessions {
			s.stop()
			live = append(live, s)
		}
		c.bridge.mu.Unlock()
		for _, s := range live {
			select {
			case <-s.exited:
			case <-time.After(5 * time.Second):
			}
		}
	})
	c.base = h.srv.URL
	return h
}

// ask sends a Chat Completions request and returns the status and body.
func (h *harness) ask(stream bool, messages ...map[string]any) (int, string) {
	h.t.Helper()
	return h.askAt("", stream, messages...)
}

// askAt asks at an effort level.
func (h *harness) askAt(effort string, stream bool, messages ...map[string]any) (int, string) {
	h.t.Helper()
	req := map[string]any{
		"model": h.model, "stream": stream, "messages": messages, "reasoning_effort": effort,
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "lookup", "description": "Look a key up.",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"key": map[string]string{"type": "string"}}},
		}}},
	}
	if h.session != "" {
		req["session"] = h.session
	}
	if h.from > 0 {
		req["from"] = h.from
	}
	body, _ := json.Marshal(req)
	post, err := http.NewRequest(http.MethodPost, h.srv.URL+"/claude/chat/completions", bytes.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	post.Header.Set(SessionHeader, h.owner)
	resp, err := http.DefaultClient.Do(post)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

// waitLog waits until the fake has written a line with want.
func (h *harness) waitLog(want string) string {
	h.t.Helper()
	for range 100 {
		data, _ := os.ReadFile(h.log)
		if strings.Contains(string(data), want) {
			return string(data)
		}
		time.Sleep(50 * time.Millisecond)
	}
	data, _ := os.ReadFile(h.log)
	h.t.Fatalf("the fake never logged %q:\n%s", want, data)
	return ""
}

// answer is a streamed reply, put back together.
type answer struct {
	text, finish string
	calls        []toolCall
	prompt, out  int
}

func parse(t *testing.T, body string) answer {
	t.Helper()
	var a answer
	if !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("the stream does not end with [DONE]: %q", body)
	}
	for _, line := range strings.Split(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
				FinishReason string `json:"finish_reason"`
			}
			Usage struct {
				Prompt int `json:"prompt_tokens"`
				Out    int `json:"completion_tokens"`
			}
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("%q: %v", data, err)
		}
		for _, ch := range chunk.Choices {
			a.text += ch.Delta.Content
			for _, tc := range ch.Delta.ToolCalls {
				if tc.Index == len(a.calls) {
					a.calls = append(a.calls, toolCall{})
				}
				c := &a.calls[tc.Index]
				c.ID += tc.ID
				c.Function.Name += tc.Function.Name
				c.Function.Arguments += tc.Function.Arguments
			}
			if ch.FinishReason != "" {
				a.finish = ch.FinishReason
			}
		}
		if chunk.Usage.Prompt > 0 {
			a.prompt, a.out = chunk.Usage.Prompt, chunk.Usage.Out
		}
	}
	return a
}

func user(text string) map[string]any   { return map[string]any{"role": "user", "content": text} }
func system(text string) map[string]any { return map[string]any{"role": "system", "content": text} }
func result(id, text string) map[string]any {
	return map[string]any{"role": "tool", "tool_call_id": id, "content": text}
}

// asked is the assistant message fx sends back for the calls it got.
func asked(calls []toolCall) map[string]any {
	var list []any
	for _, c := range calls {
		list = append(list, map[string]any{"id": c.ID, "type": "function", "function": map[string]any{"name": c.Function.Name, "arguments": c.Function.Arguments}})
	}
	return map[string]any{"role": "assistant", "content": nil, "tool_calls": list}
}

func TestText(t *testing.T) {
	h := setup(t, "text")

	status, body := h.ask(true, system("be brief"), user("hi"))
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	a := parse(t, body)
	if a.text != "Hello" || a.finish != "stop" || len(a.calls) != 0 {
		t.Errorf("answer = %+v", a)
	}
	if a.prompt != 17 || a.out != 7 {
		t.Errorf("usage = %d in, %d out, want 17 in, 7 out", a.prompt, a.out)
	}
	log := h.waitLog(`"content":"hi"`)
	if n := len(h.c.bridge.sessions); n != 1 {
		t.Errorf("%d sessions after the turn, want the idle one", n)
	}
	// Any user can read a process's arguments.
	if strings.Contains(log, "secret in args") || strings.Contains(log, "mcp config:") {
		t.Errorf("the MCP secret must reach claude in a file:\n%s", log)
	}
}

// A request without tools, such as fx naming a session, leaves no process
// to take a place.
func TestNoToolsCloses(t *testing.T) {
	h := setup(t, "text")

	body, _ := json.Marshal(map[string]any{"model": "haiku", "messages": []any{system("name it"), user("hi")}})
	resp, err := http.Post(h.srv.URL+"/claude/chat/completions", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if s, c := h.counts(); s != 0 || c != 0 {
		t.Errorf("%d live, %d closed, want none", s, c)
	}
}

func TestTextWhole(t *testing.T) {
	h := setup(t, "text")

	status, body := h.ask(false, user("hi"))
	var got struct {
		Choices []struct {
			Message      struct{ Content string }
			FinishReason string `json:"finish_reason"`
		}
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil || status != 200 || len(got.Choices) != 1 {
		t.Fatalf("status %d: %s", status, body)
	}
	if got.Choices[0].Message.Content != "Hello" || got.Choices[0].FinishReason != "stop" {
		t.Errorf("reply = %s", body)
	}
}

func TestToolRoundTrip(t *testing.T) {
	h := setup(t, "tool")
	question := user("what is alpha?")

	_, body := h.ask(true, system("be brief"), question)
	first := parse(t, body)
	if first.finish != "tool_calls" || len(first.calls) != 1 {
		t.Fatalf("first answer = %+v", first)
	}
	if c := first.calls[0]; c.ID != "toolu_a" || c.Function.Name != "lookup" || c.Function.Arguments != `{"key": "alpha"}` {
		t.Errorf("call = %+v", c)
	}

	_, body = h.ask(true, system("be brief"), question, asked(first.calls), result("toolu_a", "PELICAN"))
	second := parse(t, body)
	if second.text != "Got: PELICAN" || second.finish != "stop" {
		t.Errorf("second answer = %+v", second)
	}

	log := h.waitLog("mcp toolu_a PELICAN")
	if n := strings.Count(log, "start\n"); n != 1 {
		t.Errorf("%d processes started, want 1", n)
	}
	if !strings.Contains(log, "tools lookup\n") {
		t.Errorf("claude did not get fx's tools:\n%s", log)
	}
	if strings.Contains(log, "conversation-checkpoint") {
		t.Errorf("a checkpoint was sent:\n%s", log)
	}
}

func TestRewrittenArguments(t *testing.T) {
	h := setup(t, "tool")
	question := user("what is alpha?")

	_, body := h.ask(true, system("be brief"), question)
	first := parse(t, body)
	if len(first.calls) != 1 {
		t.Fatalf("first answer = %+v", first)
	}

	// fx fills in fields the model left out before it sends the call back.
	first.calls[0].Function.Arguments = `{"action":"run","key":"alpha"}`
	_, body = h.ask(true, system("be brief"), question, asked(first.calls), result("toolu_a", "PELICAN"))
	if second := parse(t, body); second.text != "Got: PELICAN" {
		t.Errorf("second answer = %+v", second)
	}

	log := h.waitLog("mcp toolu_a PELICAN")
	if n := strings.Count(log, "start\n"); n != 1 {
		t.Errorf("%d processes started, want 1:\n%s", n, log)
	}
}

// picture is a user message with text and an image, as fx sends one.
func picture(text string) map[string]any {
	return map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": text},
		map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:image/png;base64,aGVsbG8"}},
	}}
}

func TestImageGoesToClaude(t *testing.T) {
	h := setup(t, "text")
	h.ask(false, picture("what is this?"))

	h.waitLog(`"content":[{"text":"what is this?","type":"text"},{"source":{"data":"aGVsbG8","media_type":"image/png","type":"base64"},"type":"image"}]`)
}

func TestToolImageGoesWithItsResult(t *testing.T) {
	h := setup(t, "tool")
	question := user("what is alpha?")
	_, body := h.ask(true, question)
	first := parse(t, body)

	// fx sends a tool's images in a user message after the results.
	_, body = h.ask(true, question, asked(first.calls), result("toolu_a", "PELICAN"), picture(`The tool "lookup" returned 1 image(s).`))
	if second := parse(t, body); second.text != "Got: PELICAN" {
		t.Errorf("second answer = %+v", second)
	}

	log := h.waitLog("mcp toolu_a image image/png")
	if n := strings.Count(log, "start\n"); n != 1 {
		t.Errorf("%d processes started, want 1", n)
	}
}

func TestSteeringGoesWithTheResults(t *testing.T) {
	h := setup(t, "tool")
	question := user("what is alpha?")
	_, body := h.ask(true, question)
	first := parse(t, body)

	// fx sends the user's steering after the results and the tool's images.
	steer := user("<user_steering>\nalso beta\n</user_steering>")
	_, body = h.ask(true, question, asked(first.calls), result("toolu_a", "PELICAN"), picture(`The tool "lookup" returned 1 image(s).`), steer)
	if second := parse(t, body); !strings.Contains(second.text, "also beta") {
		t.Errorf("second answer = %+v", second)
	}

	log := h.waitLog("mcp toolu_a image image/png")
	if n := strings.Count(log, "start\n"); n != 1 {
		t.Errorf("%d processes started, want 1:\n%s", n, log)
	}
}

func TestParallelToolCalls(t *testing.T) {
	h := setup(t, "parallel")
	question := user("look up a and b")

	_, body := h.ask(true, question)
	first := parse(t, body)
	if first.finish != "tool_calls" || len(first.calls) != 2 || first.text != "" {
		t.Fatalf("first answer = %+v", first)
	}
	if first.calls[0].ID != "toolu_a" || first.calls[1].ID != "toolu_b" || first.calls[1].Function.Arguments != `{"key":"b"}` {
		t.Errorf("calls = %+v", first.calls)
	}

	// fx may answer in any order.
	_, body = h.ask(true, question, asked(first.calls), result("toolu_b", "rb"), result("toolu_a", "ra"))
	if second := parse(t, body); second.text != "A=ra B=rb" {
		t.Errorf("second answer = %+v", second)
	}
	h.waitLog("mcp toolu_b rb")
}

func TestMCPNeedsTheSecret(t *testing.T) {
	h := setup(t, "text")
	post := func(auth string) int {
		req, _ := http.NewRequest("POST", h.srv.URL+"/claude-mcp/nobody", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	for _, auth := range []string{"", "Bearer nope", "Bearer "} {
		if got := post(auth); got != http.StatusUnauthorized {
			t.Errorf("%q: status %d, want 401", auth, got)
		}
	}
	// With the secret the request gets as far as finding no such session.
	if got := post("Bearer " + h.c.secret()); got != http.StatusNotFound {
		t.Errorf("with the secret: status %d, want 404", got)
	}
}

func TestNotLoggedIn(t *testing.T) {
	h := setup(t, "error")

	for _, stream := range []bool{true, false} {
		h.session = fmt.Sprint("conv-", stream)
		status, body := h.ask(stream, user("hi"))
		if status != http.StatusBadGateway || !strings.Contains(body, "Not logged in") {
			t.Errorf("stream=%v: status %d: %s", stream, status, body)
		}
	}
}

func TestRefusal(t *testing.T) {
	h := setup(t, "refusal")

	_, body := h.ask(true, user("hi"))
	if a := parse(t, body); a.text != "Sure, " || a.finish != "content_filter" {
		t.Errorf("answer = %+v", a)
	}
}

func TestUnmatchedHistoryFails(t *testing.T) {
	h := setup(t, "tool")

	_, body := h.ask(true, user("what is alpha?"))
	if first := parse(t, body); first.finish != "tool_calls" {
		t.Fatalf("first answer = %+v", first)
	}

	// The history is not the one claude has: claude takes no other.
	status, body := h.ask(true, user("q1"), map[string]any{"role": "assistant", "content": "a1"}, user("q2"))
	if status != http.StatusConflict || !strings.Contains(body, "cannot continue this conversation") {
		t.Fatalf("status %d: %s", status, body)
	}
	if log := h.waitLog("interrupt"); strings.Count(log, "start\n") != 1 {
		t.Errorf("a process started for the other history:\n%s", log)
	}
}

// A conversation that did not start here gets no process: claude cannot
// take its history.
func TestForeignHistoryFails(t *testing.T) {
	h := setup(t, "text")

	status, body := h.ask(true, user("hi"), assistant("Hello"), user("again"))
	if status != http.StatusConflict {
		t.Fatalf("status %d: %s", status, body)
	}
	h.session = ""
	if status, body := h.ask(true, user("hi"), assistant("Hello"), user("again")); status != http.StatusConflict {
		t.Fatalf("a request of its own: status %d: %s", status, body)
	}
}

// counts is how many live processes the bridge has, and closed how many
// it can resume.
func (h *harness) counts() (sessions, closed int) {
	h.c.bridge.mu.Lock()
	defer h.c.bridge.mu.Unlock()
	return len(h.c.bridge.sessions), len(h.c.bridge.closed)
}

// say asks for a plain answer and checks it.
func (h *harness) say(messages ...map[string]any) {
	h.t.Helper()
	status, body := h.ask(true, messages...)
	if a := parse(h.t, body); status != 200 || a.text != "Hello" {
		h.t.Fatalf("status %d, answer %+v", status, a)
	}
}

func assistant(text string) map[string]any {
	return map[string]any{"role": "assistant", "content": text}
}

func TestSecondTurnContinuesTheProcess(t *testing.T) {
	h := setup(t, "text")

	h.say(system("be brief"), user("hi"))
	h.say(system("be brief"), user("hi"), assistant("Hello"), user("again"), user("and more"))

	log := h.waitLog(`and more`)
	if n := strings.Count(log, "start\n"); n != 1 {
		t.Errorf("%d processes started, want 1:\n%s", n, log)
	}
	if !strings.Contains(log, `"content":"again\n\nand more"`) || strings.Contains(log, "conversation-checkpoint") {
		t.Errorf("the new messages are not one plain turn:\n%s", log)
	}
}

func TestIdleProcessResumes(t *testing.T) {
	h := setup(t, "text")
	h.c.bridge.idle = 50 * time.Millisecond

	h.say(user("hi"))
	for range 100 {
		if s, c := h.counts(); s == 0 && c == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if s, c := h.counts(); s != 0 || c != 1 {
		t.Fatalf("%d live, %d closed, want 0 and 1", s, c)
	}

	h.say(user("hi"), assistant("Hello"), user("again"))

	log := h.waitLog(`"content":"again"`)
	_, sid, _ := strings.Cut(log, "init ")
	sid, _, _ = strings.Cut(sid, "\n")
	if n := strings.Count(log, "start\n"); n != 2 || !strings.Contains(log, "resume "+sid+"\n") || !strings.Contains(log, "--resume "+sid) {
		t.Errorf("want a second process resumed from %q:\n%s", sid, log)
	}
	if strings.Contains(log, "conversation-checkpoint") {
		t.Errorf("a checkpoint was sent:\n%s", log)
	}
	if _, c := h.counts(); c != 0 {
		t.Errorf("%d closed sessions stayed after the resume", c)
	}
}

func TestInterruptedTurnResumes(t *testing.T) {
	h := setup(t, "text")

	ctx, cancel := context.WithCancel(context.Background())
	body, _ := json.Marshal(map[string]any{"model": "sonnet", "stream": true, "messages": []any{user("answer slowly")}, "session": "conv",
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}}})
	req, _ := http.NewRequestWithContext(ctx, "POST", h.srv.URL+"/claude/chat/completions", bytes.NewReader(body))
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	h.waitLog(`"content":"answer slowly"`)
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	for range 100 {
		if s, c := h.counts(); s == 0 && c == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if s, c := h.counts(); s != 0 || c != 1 {
		t.Fatalf("%d live, %d closed, want 0 and 1", s, c)
	}

	// fx keeps nothing of the interrupted reply.
	h.say(user("answer slowly"), user("what now"))

	log := h.waitLog(`"content":"what now"`)
	_, sid, _ := strings.Cut(log, "init ")
	sid, _, _ = strings.Cut(sid, "\n")
	if !strings.Contains(log, "interrupt\n") || !strings.Contains(log, "--resume "+sid) {
		t.Errorf("want claude interrupted and resumed from %q:\n%s", sid, log)
	}
	if strings.Contains(log, "conversation-checkpoint") {
		t.Errorf("a checkpoint was sent:\n%s", log)
	}
}

func TestInterruptedWhileToolsRanResumes(t *testing.T) {
	h := setup(t, "tool")

	_, body := h.ask(true, user("what is alpha?"))
	first := parse(t, body)
	if first.finish != "tool_calls" {
		t.Fatalf("first answer = %+v", first)
	}

	// fx stopped the turn while the tool ran, and tells of it: the call
	// with a note of what had run, its notice, and that the turn ended.
	stopped := asked(first.calls)
	stopped["content"] = "Interrupted by user after completing 1 tool call: read_file."
	status, body := h.ask(true, user("what is alpha?"), stopped, result(first.calls[0].ID, "aborted"), user("<turn_aborted>"), user("go on"))
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	log := h.waitLog(`go on`)
	_, sid, _ := strings.Cut(log, "init ")
	sid, _, _ = strings.Cut(sid, "\n")
	if !strings.Contains(log, "interrupt\n") || !strings.Contains(log, "--resume "+sid) {
		t.Errorf("want claude interrupted and resumed from %q:\n%s", sid, log)
	}
	if strings.Contains(log, "Interrupted by user") {
		t.Errorf("claude got fx's account of the stopped turn:\n%s", log)
	}
}

func TestStoppedReplyResumesPastFxAccount(t *testing.T) {
	c := withState(t)
	hi := message{Role: "user", Content: json.RawMessage(`"hi"`)}
	note := message{Role: "assistant", Content: json.RawMessage(`"Interrupted by user after completing 1 tool call: shell."`)}
	aborted := message{Role: "user", Content: json.RawMessage(`"<turn_aborted>"`)}
	again := message{Role: "user", Content: json.RawMessage(`"again"`)}
	other := message{Role: "assistant", Content: json.RawMessage(`""`), ToolCalls: []toolCall{{ID: "call_x"}}}
	msgs := []message{hi, note, aborted, again}
	fps := []string{fingerprint(hi), fingerprint(note), fingerprint(aborted), fingerprint(again)}

	// A reply stopped mid-stream has no echo: fx's text of it is not claude's.
	c.bridge.closed = []*closedSession{{conv: "a", model: "sonnet", claudeID: "x", seen: []string{fingerprint(hi)}, interrupted: true}}
	if cs, tail, why := c.reopen(msgs, fps, "a"); cs == nil || len(tail) != 2 {
		t.Fatalf("not resumed past fx's account: %v, %v, %s", cs, tail, why)
	}

	// Without an interruption, such as when claude exited after its tools
	// ran, a reply claude did not write is not fx's account of one.
	c.bridge.closed = []*closedSession{{conv: "a", model: "sonnet", claudeID: "x", seen: []string{fingerprint(hi)}}}
	if cs, _, _ := c.reopen(msgs, fps, "a"); cs != nil {
		t.Errorf("resumed past a reply of a turn nobody stopped")
	}

	// A call claude did not make is not fx's account.
	c.bridge.closed = []*closedSession{{conv: "a", model: "sonnet", claudeID: "x", seen: []string{fingerprint(hi)}, interrupted: true}}
	if cs, _, _ := c.reopen([]message{hi, other, again}, []string{fingerprint(hi), fingerprint(other), fingerprint(again)}, "a"); cs != nil {
		t.Errorf("resumed past a call claude did not make")
	}

	// A finished reply is claude's own: fx sends it back as it was.
	c.bridge.closed = []*closedSession{{conv: "a", model: "sonnet", claudeID: "x", seen: []string{fingerprint(hi)}, echo: fingerprint(message{Role: "assistant", Content: json.RawMessage(`"Hello"`)})}}
	if cs, _, _ := c.reopen(msgs, fps, "a"); cs != nil {
		t.Errorf("resumed with another answer in place of claude's")
	}
}

func TestResumeStaysInItsConversation(t *testing.T) {
	c := withState(t)
	hi := message{Role: "user", Content: json.RawMessage(`"hi"`)}
	again := message{Role: "user", Content: json.RawMessage(`"again"`)}
	// An interrupted turn has no answer to tell its conversation by.
	c.bridge.closed = []*closedSession{{conv: "a", model: "sonnet", claudeID: "x", seen: []string{fingerprint(hi)}}}

	msgs := []message{hi, again}
	fps := []string{fingerprint(hi), fingerprint(again)}
	if cs, _, _ := c.reopen(msgs, fps, "b"); cs != nil {
		t.Errorf("another conversation took the session")
	}
	if cs, tail, _ := c.reopen(msgs, fps, "a"); cs == nil || len(tail) != 1 {
		t.Errorf("its conversation did not take it: %v, %v", cs, tail)
	}
}

func TestFailedStartKeepsTheResume(t *testing.T) {
	h := setup(t, "text")
	h.c.bridge.idle = 50 * time.Millisecond

	h.say(user("hi"))
	for range 100 {
		if s, c := h.counts(); s == 0 && c == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// As when claude fails to start.
	bin := h.c.bin
	h.c.bin = filepath.Join(t.TempDir(), "missing")
	if status, _ := h.ask(true, user("hi"), assistant("Hello"), user("again")); status != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", status)
	}
	if _, c := h.counts(); c != 1 {
		t.Fatalf("%d closed sessions, want the one to resume", c)
	}

	h.c.bin = bin
	h.say(user("hi"), assistant("Hello"), user("again"))
	log := h.waitLog(`"content":"again"`)
	if !strings.Contains(log, "--resume ") || strings.Contains(log, "conversation-checkpoint") {
		t.Errorf("want the retry resumed:\n%s", log)
	}
}

func TestChatWaitsForInstall(t *testing.T) {
	h := setup(t, "text")
	script, err := os.ReadFile(h.c.bin)
	if err != nil {
		t.Fatal(err)
	}
	h.c.bin = ""

	// The daemon is still downloading the new claude.
	path := Path(h.c.cfg)
	os.MkdirAll(filepath.Dir(path), 0o755)
	unlock, err := filelock.Lock(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		os.WriteFile(path, script, 0o700)
		unlock()
	}()

	h.say(user("hi"))
}

func TestStopWhileInstalling(t *testing.T) {
	h := setup(t, "text")
	h.c.bin = ""
	path := Path(h.c.cfg)
	os.MkdirAll(filepath.Dir(path), 0o755)
	unlock, err := filelock.Lock(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	ctx, cancel := context.WithCancel(t.Context())
	body := []byte(`{"model":"sonnet","messages":[{"role":"user","content":"hi"}]}`)
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/claude/chat/completions", bytes.NewReader(body))
	done := make(chan struct{})
	go func() {
		h.c.Chat(httptest.NewRecorder(), r, body)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the stopped reply waited for the download")
	}
}

func TestSystemChangeResumes(t *testing.T) {
	h := setup(t, "text")

	h.say(system("first"), user("hi"))
	h.say(system("second"), user("hi"), assistant("Hello"), user("again"))

	log := h.waitLog(`"content":"again"`)
	if n := strings.Count(log, "start\n"); n != 2 || !strings.Contains(log, "--resume ") {
		t.Errorf("want a second process with --resume:\n%s", log)
	}
	if !strings.Contains(log, "system first\n") || !strings.Contains(log, "system second\n") {
		t.Errorf("the new process did not read the new system prompt:\n%s", log)
	}
	if s, c := h.counts(); s != 1 || c != 0 {
		t.Errorf("%d live, %d closed, want 1 and 0", s, c)
	}
}

func TestEffortChangeResumes(t *testing.T) {
	h := setup(t, "text")

	h.askAt("high", true, user("hi"))
	h.askAt("max", true, user("hi"), assistant("Hello"), user("again"))

	log := h.waitLog(`"content":"again"`)
	if !strings.Contains(log, "--effort high") || !strings.Contains(log, "--effort max --resume ") {
		t.Errorf("want --effort high, then max with --resume:\n%s", log)
	}
}

func TestWindowIsLearned(t *testing.T) {
	h := setup(t, "text")
	if w := Window(h.c.cfg, "sonnet"); w != window {
		t.Fatalf("window before claude says = %d", w)
	}

	h.say(user("hi"))

	for range 100 {
		if Window(h.c.cfg, "sonnet") == 1000000 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if w := Window(h.c.cfg, "sonnet"); w != 1000000 {
		t.Fatalf("window = %d, want claude's 1000000", w)
	}
	data, _ := os.ReadFile(fxsettings.Path(h.c.cfg))
	if !strings.Contains(string(data), `"sonnet":{"context_window":1000000`) {
		t.Errorf("fx was not told:\n%s", data)
	}
}

func TestLimitClosesTheOldest(t *testing.T) {
	h := setup(t, "text")
	h.c.bridge.max = 1

	h.say(user("one"))
	h.session = "conv2"
	h.say(user("two"))

	if s, c := h.counts(); s != 1 || c != 1 {
		t.Errorf("%d live, %d closed, want 1 and 1", s, c)
	}
	if n := strings.Count(h.waitLog("start\n"), "start\n"); n != 2 {
		t.Errorf("%d processes started, want 2", n)
	}
}

func TestBusySessionIsNotTaken(t *testing.T) {
	h := setup(t, "text")
	h.say(user("hi"))

	h.c.bridge.mu.Lock()
	var s *session
	for _, s = range h.c.bridge.sessions {
	}
	s.mu.Lock()
	s.busy = true
	s.mu.Unlock()
	h.c.bridge.mu.Unlock()

	msgs := []message{{Role: "user", Content: json.RawMessage(`"hi"`)}, {Role: "assistant", Content: json.RawMessage(`"Hello"`)}, {Role: "user", Content: json.RawMessage(`"again"`)}}
	fps := []string{fingerprint(msgs[0]), fingerprint(msgs[1]), fingerprint(msgs[2])}
	got, _, why := h.c.resume(msgs, fps, s.key, "conv", s.system)
	if got != nil || why != "busy" {
		t.Errorf("took a busy session: %v, %q", got, why)
	}

	s.mu.Lock()
	s.free()
	s.mu.Unlock()
	if got, turn, why := h.c.resume(msgs, fps, s.key, "conv", s.system); got != s || turn.text != "again" {
		t.Errorf("did not take the idle session: %v, %q, %q", got, turn.text, why)
	}
}

func TestNoMemoryRefusesAProcessOverTheLimit(t *testing.T) {
	h := setup(t, "text")
	h.c.bridge.max = 1
	free := int64(minFree - 1)
	h.c.bridge.free = func() (int64, bool) { return free, true }

	h.say(user("one"))
	// Under the limit the memory is not checked.
	if s, _ := h.counts(); s != 1 {
		t.Fatalf("%d live, want 1", s)
	}

	// Hold the only process, so none can be closed.
	h.c.bridge.mu.Lock()
	for _, s := range h.c.bridge.sessions {
		s.mu.Lock()
		s.busy = true
		s.mu.Unlock()
	}
	h.c.bridge.mu.Unlock()

	body, _ := json.Marshal(map[string]any{"model": "sonnet", "messages": []any{map[string]any{"role": "user", "content": "other"}}, "session": "conv2"})
	rec := httptest.NewRecorder()
	h.c.Chat(rec, httptest.NewRequest("POST", "/", bytes.NewReader(body)), body)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "30" {
		t.Errorf("got %d, Retry-After %q, want 429 and 30", rec.Code, rec.Header().Get("Retry-After"))
	}
	if s, _ := h.counts(); s != 1 {
		t.Errorf("%d live after the refusal, want 1", s)
	}

	free = minFree
	rec = httptest.NewRecorder()
	h.c.Chat(rec, httptest.NewRequest("POST", "/", bytes.NewReader(body)), body)
	if rec.Code != http.StatusOK {
		t.Errorf("with room, got %d: %s", rec.Code, rec.Body)
	}
	if n := strings.Count(h.waitLog("start\n"), "start\n"); n != 2 {
		t.Errorf("%d processes started, want 2", n)
	}
}

func TestIdleProcessClosesWithoutMemoryCheck(t *testing.T) {
	h := setup(t, "text")
	h.c.bridge.max = 1
	h.c.bridge.free = func() (int64, bool) { t.Error("memory checked although a process could close"); return 0, true }

	h.say(user("one"))
	h.session = "conv2"
	h.say(user("two"))
}

func TestLimitFromConfig(t *testing.T) {
	if c := New(config.Config{ClaudeProcesses: 4}); c.bridge.limit() != 4 {
		t.Errorf("limit = %d, want 4", c.bridge.limit())
	}
	if c := New(config.Config{}); c.bridge.limit() != 2 {
		t.Errorf("limit = %d, want 2", c.bridge.limit())
	}
}

func TestInactiveFile(t *testing.T) {
	if n := inactiveFile("anon 10\nfile 50\ninactive_file 30\nactive_file 20\n"); n != 30 {
		t.Errorf("inactive_file = %d, want 30", n)
	}
	if n := inactiveFile("anon 10\n"); n != 0 {
		t.Errorf("without the line = %d, want 0", n)
	}
}

// fakeTranscript writes the transcript the real claude keeps and the fake
// does not.
func fakeTranscript(t *testing.T, c *Claude, claudeID string) {
	t.Helper()
	transcript := filepath.Join(ConfigDir(c.cfg), "projects", "work", claudeID+".jsonl")
	os.MkdirAll(filepath.Dir(transcript), 0o700)
	if err := os.WriteFile(transcript, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRestartResumes(t *testing.T) {
	h := setup(t, "text")

	h.say(user("hi"))
	// den stops without Close: the conversation was kept after the turn.
	kept, err := readConversations(h.c.cfg)
	if err != nil || len(kept) != 1 || kept[0].Conv != "conv" || kept[0].Owner != "conv" {
		t.Fatalf("kept %+v, %v", kept, err)
	}
	fakeTranscript(t, h.c, kept[0].ClaudeID)

	// den starts again: the bridge knows nothing until Restore.
	h.c.bridge.mu.Lock()
	for _, s := range h.c.bridge.sessions {
		s.stop()
	}
	h.c.bridge.sessions, h.c.bridge.closed = nil, nil
	h.c.bridge.mu.Unlock()
	h.c.Restore()

	h.say(user("hi"), assistant("Hello"), user("again"))
	log := h.waitLog(`"content":"again"`)
	_, sid, _ := strings.Cut(log, "init ")
	sid, _, _ = strings.Cut(sid, "\n")
	if n := strings.Count(log, "start\n"); n != 2 || !strings.Contains(log, "--resume "+sid) {
		t.Errorf("want a second process resumed from %q:\n%s", sid, log)
	}
}

// den restarted while claude waited for a tool: fx answers the call with
// its notice, and the user's message goes on.
func TestRestartWhileToolsRanResumes(t *testing.T) {
	h := setup(t, "tool")

	_, body := h.ask(true, user("what is alpha?"))
	first := parse(t, body)
	if first.finish != "tool_calls" {
		t.Fatalf("first answer = %+v", first)
	}
	kept, err := readConversations(h.c.cfg)
	if err != nil || len(kept) != 1 {
		t.Fatalf("kept %+v, %v", kept, err)
	}
	fakeTranscript(t, h.c, kept[0].ClaudeID)

	h.c.bridge.mu.Lock()
	for _, s := range h.c.bridge.sessions {
		s.stop()
	}
	h.c.bridge.sessions, h.c.bridge.closed = nil, nil
	h.c.bridge.mu.Unlock()
	h.c.Restore()

	status, body := h.ask(true, user("what is alpha?"), asked(first.calls), result(first.calls[0].ID, "aborted"), user("<turn_aborted>"), user("go on"))
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	log := h.waitLog(`go on`)
	if !strings.Contains(log, "--resume "+kept[0].ClaudeID) {
		t.Errorf("want claude resumed from %q:\n%s", kept[0].ClaudeID, log)
	}
	if strings.Contains(log, "aborted\"") {
		t.Errorf("claude got fx's notice of the stopped call:\n%s", log)
	}
}

// A conversation whose transcript is gone fails rather than starts over.
func TestLostTranscriptFails(t *testing.T) {
	h := setup(t, "text")

	h.say(user("hi"))
	h.c.bridge.mu.Lock()
	for _, s := range h.c.bridge.sessions {
		s.stop()
	}
	h.c.bridge.sessions, h.c.bridge.closed = nil, nil
	h.c.bridge.mu.Unlock()
	h.c.Restore()

	if status, body := h.ask(true, user("hi"), assistant("Hello"), user("again")); status != http.StatusConflict {
		t.Errorf("status %d: %s", status, body)
	}
}

// fx leaves out the messages claude took: the bridge knows them by their
// fingerprints.
func TestLeftOutMessages(t *testing.T) {
	h := setup(t, "text")

	h.say(system("be brief"), user("hi"))
	h.from = 1
	h.say(system("be brief"), assistant("Hello"), user("again"))
	log := h.waitLog(`"content":"again"`)
	if n := strings.Count(log, "start\n"); n != 1 {
		t.Errorf("%d processes started, want 1:\n%s", n, log)
	}

	// More than claude took is a gap.
	h.from = 9
	if status, body := h.ask(true, system("be brief"), user("more")); status != http.StatusConflict {
		t.Errorf("status %d: %s", status, body)
	}
	// So is a conversation the bridge does not know.
	h.session, h.from = "other", 1
	if status, body := h.ask(true, user("more")); status != http.StatusConflict {
		t.Errorf("status %d: %s", status, body)
	}
}

func TestModelChangeResumes(t *testing.T) {
	h := setup(t, "text")

	h.say(user("hi"))
	h.model = "opus"
	h.say(user("hi"), assistant("Hello"), user("again"))

	log := h.waitLog(`"content":"again"`)
	if n := strings.Count(log, "start\n"); n != 2 || !strings.Contains(log, "--model opus --resume ") {
		t.Errorf("want a second process on opus with --resume:\n%s", log)
	}
}

func TestUnknownEffortFails(t *testing.T) {
	h := setup(t, "text")
	if status, body := h.askAt("extreme", true, user("hi")); status != http.StatusBadRequest {
		t.Errorf("status %d: %s", status, body)
	}
}

func TestUnknownPartFails(t *testing.T) {
	h := setup(t, "text")
	file := map[string]any{"role": "user", "content": []any{map[string]any{"type": "file", "file": map[string]any{"file_data": "x"}}}}
	if status, body := h.ask(true, file); status != http.StatusBadRequest || !strings.Contains(body, `"file" part`) {
		t.Errorf("status %d: %s", status, body)
	}
}

// A failed user turn is taken again when fx repeats it, in the same
// process.
func TestFailedTurnIsTakenAgain(t *testing.T) {
	h := setup(t, "refusal")

	h.ask(true, user("hi"))
	if s, _ := h.counts(); s != 1 {
		t.Fatalf("%d live, want the process kept", s)
	}
	if status, body := h.ask(true, user("hi")); status != 200 {
		t.Errorf("a repeat: status %d: %s", status, body)
	}
	log := h.waitLog("start\n")
	for range 50 {
		if strings.Count(log, `"content":"hi"`) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
		data, _ := os.ReadFile(h.log)
		log = string(data)
	}
	if strings.Count(log, "start\n") != 1 || strings.Count(log, `"content":"hi"`) != 2 {
		t.Errorf("want the turn again in one process:\n%s", log)
	}
}

// A conversation an older den kept is taken by the request it begins.
func TestLegacyConversationIsAdopted(t *testing.T) {
	h := setup(t, "text")
	hi := message{Role: "user", Content: json.RawMessage(`"hi"`)}
	hello := message{Role: "assistant", Content: json.RawMessage(`"Hello"`)}
	os.MkdirAll(filepath.Dir(legacyFile(h.c.cfg)), 0o700)
	data, _ := json.Marshal([]saved{{Conv: "conv/abc", Model: "sonnet", ClaudeID: "old", Seen: []string{fingerprint(hi)}, Echo: fingerprint(hello)}})
	os.WriteFile(legacyFile(h.c.cfg), data, 0o600)
	fakeTranscript(t, h.c, "old")
	h.c.Restore()

	h.say(user("hi"), assistant("Hello"), user("again"))
	if log := h.waitLog(`"content":"again"`); !strings.Contains(log, "--resume old") {
		t.Errorf("want the old conversation resumed:\n%s", log)
	}
	if _, err := os.Stat(legacyFile(h.c.cfg)); !os.IsNotExist(err) {
		t.Errorf("the old file stayed: %v", err)
	}
}

func TestCloseRefusesNewRequests(t *testing.T) {
	h := setup(t, "text")
	if err := h.c.Close(); err != nil {
		t.Fatal(err)
	}
	if status, body := h.ask(true, user("hi")); status != http.StatusServiceUnavailable {
		t.Errorf("status %d after Close: %s", status, body)
	}
}

// A subagent's conversation goes with den's session, also when its parent
// runs on another model, which the bridge never sees.
func TestForgetSubagent(t *testing.T) {
	h := setup(t, "text")
	h.session, h.owner = "child", "s1"
	h.say(user("hi"))
	h.c.ForgetSession("s2")
	if live, _ := h.counts(); live != 1 {
		t.Fatalf("%d live after another session went, want 1", live)
	}
	h.c.ForgetSession("s1")
	if live, closed := h.counts(); live != 0 || closed != 0 {
		t.Errorf("%d live and %d closed, want none", live, closed)
	}
	if kept, _ := readConversations(h.c.cfg); len(kept) != 0 {
		t.Errorf("kept %+v", kept)
	}
}

func TestForgetSession(t *testing.T) {
	c := withState(t)
	project := filepath.Join(ConfigDir(c.cfg), "projects", "work")
	os.MkdirAll(project, 0o700)
	for _, id := range []string{"x1", "x2", "y1"} {
		os.WriteFile(filepath.Join(project, id+".jsonl"), nil, 0o600)
	}
	ended := make(chan struct{})
	close(ended)
	c.bridge.closed = []*closedSession{
		{conv: "x", owner: "x", model: "sonnet", claudeID: "x1", exited: ended},
		{conv: "child", owner: "x", model: "sonnet", claudeID: "x2", exited: ended},
		{conv: "xy", owner: "xy", model: "sonnet", claudeID: "y1", exited: ended},
	}
	for _, cs := range c.bridge.closed {
		c.keep(cs)
	}

	c.ForgetSession("x")
	if len(c.bridge.closed) != 1 || c.bridge.closed[0].claudeID != "y1" {
		t.Errorf("closed %+v, want only y1", c.bridge.closed)
	}
	for _, id := range []string{"x1", "x2"} {
		if _, err := os.Stat(filepath.Join(project, id+".jsonl")); !os.IsNotExist(err) {
			t.Errorf("%s's transcript is kept: %v", id, err)
		}
	}
	if _, err := os.Stat(filepath.Join(project, "y1.jsonl")); err != nil {
		t.Errorf("y1's transcript is gone: %v", err)
	}
	if kept, _ := readConversations(c.cfg); len(kept) != 1 || kept[0].Conv != "xy" {
		t.Errorf("kept %+v, want only xy", kept)
	}
}

func TestCompactIdleProcess(t *testing.T) {
	h := setup(t, "text")

	h.say(user("hi"))
	if err := h.c.Compact(t.Context(), "conv"); err != nil {
		t.Fatal(err)
	}
	h.waitLog(`"content":"/compact"`)

	// The process takes its next turn as before.
	h.say(user("hi"), assistant("Hello"), user("again"))
	if log := h.waitLog(`"content":"again"`); strings.Count(log, "start\n") != 1 || strings.Count(log, "/compact") != 1 {
		t.Errorf("want one process and one compaction:\n%s", log)
	}
}

// closeIdle waits for the harness's one process to close as idle.
func (h *harness) closeIdle() {
	h.t.Helper()
	for range 100 {
		if s, c := h.counts(); s == 0 && c == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatal("the process did not close")
}

// A conversation without a live process compacts at once in one of its own,
// and goes on from there.
func TestCompactClosed(t *testing.T) {
	h := setup(t, "text")
	h.c.bridge.idle = 50 * time.Millisecond

	h.say(user("hi"))
	h.closeIdle()
	if err := h.c.Compact(t.Context(), "conv"); err != nil {
		t.Fatal(err)
	}
	if log := h.waitLog(`"content":"/compact"`); strings.Count(log, "\nresume ") != 1 {
		t.Errorf("want the conversation resumed to compact:\n%s", log)
	}
	if s, c := h.counts(); s != 0 || c != 1 {
		t.Errorf("%d live and %d closed, want the process closed", s, c)
	}

	h.say(user("hi"), assistant("Hello"), user("again"))
	if log := h.waitLog(`"content":"again"`); strings.Count(log, "/compact") != 1 {
		t.Errorf("want one compaction:\n%s", log)
	}
}

// A compaction that fails says why and leaves the conversation to go on.
func TestCompactFailure(t *testing.T) {
	for _, closed := range []bool{false, true} {
		h := setup(t, "compact-fails")
		if closed {
			h.c.bridge.idle = 50 * time.Millisecond
		}

		h.say(user("hi"))
		if closed {
			h.closeIdle()
		}
		if err := h.c.Compact(t.Context(), "conv"); err == nil {
			t.Fatalf("closed %v: want the failure", closed)
		}
		h.say(user("hi"), assistant("Hello"), user("again"))
	}
}

// A compaction that hangs ends with its context, and the conversation goes
// on.
func TestCompactStops(t *testing.T) {
	for _, closed := range []bool{false, true} {
		h := setup(t, "compact-hangs")
		if closed {
			h.c.bridge.idle = 50 * time.Millisecond
		}

		h.say(user("hi"))
		if closed {
			h.closeIdle()
		}
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		err := h.c.Compact(ctx, "conv")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("closed %v: err = %v", closed, err)
		}
		if s, c := h.counts(); s != 0 || c != 1 {
			t.Errorf("closed %v: %d live and %d closed, want the process closed", closed, s, c)
		}
		h.say(user("hi"), assistant("Hello"), user("again"))
	}
}

func TestCompactUnknownSession(t *testing.T) {
	c := withState(t)
	if err := c.Compact(t.Context(), "none"); !errors.Is(err, ErrNoConversation) {
		t.Errorf("err = %v", err)
	}
}

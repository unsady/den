// Command fakemodel is a model provider for scripts/check-turn.sh: it
// speaks OpenAI's chat completions over https and answers every request
// with the same words, so a check can see a reply go through den.
//
//	fakemodel <addr> <cert> <key>
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
)

// Reply is what every answer says.
const Reply = "Hello from the fake model."

func main() {
	if len(os.Args) != 4 {
		log.Fatal("usage: fakemodel <addr> <cert> <key>")
	}

	http.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []map[string]string{{"id": "echo", "object": "model"}}})
	})
	http.HandleFunc("POST /v1/chat/completions", answer)
	log.Fatal(http.ListenAndServeTLS(os.Args[1], os.Args[2], os.Args[3], nil))
}

func answer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	log.Printf("%s stream=%v", req.Model, req.Stream)

	usage := map[string]int{"prompt_tokens": 10, "completion_tokens": 6, "total_tokens": 16}
	if !req.Stream {
		json.NewEncoder(w).Encode(map[string]any{
			"id": "fake", "object": "chat.completion", "model": req.Model,
			"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": Reply}}},
			"usage":   usage,
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		w.(http.Flusher).Flush()
	}
	chunk := func(delta map[string]string, finish any) map[string]any {
		return map[string]any{"id": "fake", "object": "chat.completion.chunk", "model": req.Model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}}}
	}
	send(chunk(map[string]string{"role": "assistant", "content": ""}, nil))
	send(chunk(map[string]string{"content": Reply}, nil))
	send(chunk(map[string]string{}, "stop"))
	send(map[string]any{"id": "fake", "object": "chat.completion.chunk", "model": req.Model, "choices": []any{}, "usage": usage})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

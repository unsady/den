package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/runner"
	"github.com/unsady/den/internal/store"
)

// The nightly review gets a part that fits the model's context window, and
// the next part starts where den marked the last one read.
func TestDigestParts(t *testing.T) {
	cfg := config.Config{State: t.TempDir(), Space: t.TempDir(), Sessions: t.TempDir()}
	db, err := store.Open(filepath.Join(cfg.State, store.File))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Two sessions of about 600 characters each, and a model whose window
	// holds one of them.
	base := time.Now().Add(-time.Hour).UnixMilli()
	var index strings.Builder
	for i, id := range []string{"first", "second"} {
		at := base + int64(i)*60_000
		text := strings.Repeat(id+" ", 100)
		log := fmt.Sprintf(`{"kind":"item","type":"user","ts":%d,"data":{"text":"%s"}}`+"\n", at, text) +
			fmt.Sprintf(`{"kind":"item","type":"assistant","ts":%d,"data":{"text":"ok"}}`+"\n", at+1000)
		writeFile(t, filepath.Join(cfg.Sessions, id, "log.jsonl"), log)
		fmt.Fprintf(&index, `{"op":"put","id":"%s","role":"root","title":"%s","created":%d,"updated":%d}`+"\n", id, id, at, at+1000)
	}
	writeFile(t, filepath.Join(cfg.Sessions, "index.jsonl"), index.String())
	writeFile(t, filepath.Join(cfg.State, "grok-windows.json"), `{"small":1000}`)

	d := &daemon{ctx: context.Background(), cfg: cfg, db: db}
	choice := runner.Choice{Provider: "grok", Model: "small"}

	part, err := d.digest(choice)
	if err != nil {
		t.Fatal(err)
	}
	if part.Count != 1 || part.Rest != 1 || !strings.Contains(part.Text, "first first") {
		t.Fatalf("want the first session and one more, got %d and %d more:\n%s", part.Count, part.Rest, part.Text)
	}

	d.review(part.End)
	if !d.reviewed().Equal(part.End) {
		t.Fatalf("want the stamp at %v, got %v", part.End, d.reviewed())
	}
	part, err = d.digest(choice)
	if err != nil {
		t.Fatal(err)
	}
	if part.Count != 1 || part.Rest != 0 || !strings.Contains(part.Text, "second second") {
		t.Fatalf("want the second session alone, got %d and %d more:\n%s", part.Count, part.Rest, part.Text)
	}
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

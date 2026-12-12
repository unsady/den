package transcribe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unsady/den/internal/config"
)

func TestText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Errorf("no file: %v", err)
			return
		}
		audio, _ := io.ReadAll(file)
		if header.Filename != "voice.ogg" || string(audio) != "ogg bytes" {
			t.Errorf("file %q holds %q", header.Filename, audio)
		}
		if r.FormValue("model") != "whisper-large-v3-turbo" || r.FormValue("response_format") != "json" {
			t.Errorf("form %v", r.Form)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("authorization %q", got)
		}
		_, _ = io.WriteString(w, `{"text":"  hello, the deploy is ready  "}`)
	}))
	defer server.Close()

	cfg := config.Config{
		Secrets:         t.TempDir(),
		TranscribeURL:   server.URL,
		TranscribeModel: "whisper-large-v3-turbo",
	}
	if err := os.WriteFile(filepath.Join(cfg.Secrets, "transcribe_key"), []byte("sk-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	text, err := Text(context.Background(), cfg, "/inbox/voice.ogg", []byte("ogg bytes"))
	if err != nil || text != "hello, the deploy is ready" {
		t.Fatalf("Text = %q, %v", text, err)
	}
}

func TestTextErrors(t *testing.T) {
	if _, err := Text(context.Background(), config.Config{}, "/inbox/voice.ogg", nil); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("unset URL: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "model not loaded", http.StatusInternalServerError)
	}))
	defer server.Close()

	_, err := Text(context.Background(), config.Config{TranscribeURL: server.URL}, "/inbox/voice.ogg", []byte("x"))
	if err == nil || !strings.Contains(err.Error(), "HTTP 500: model not loaded") {
		t.Fatalf("server error: %v", err)
	}
}

// fakeTools puts opusdec and transcribe-cli stand-ins first on PATH.
// transcribe-cli writes what opusdec "decoded" with its language and model.
func fakeTools(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	tools := map[string]string{
		"opusdec": "#!/bin/sh\n{ printf 'decoded '; cat \"$4\"; } > \"$5\"\n",
		"transcribe-cli": `#!/bin/sh
lang=none
while [ $# -gt 1 ]; do
	case "$1" in
	--language) lang=$2; shift ;;
	--model) model=$(cat "$2"); shift ;;
	--output) out=$2; shift ;;
	esac
	shift
done
echo "audio: $1"
printf ' heard %s\n lang=%s model=%s\n' "$(cat "$1")" "$lang" "$model" > "$out"
`,
	}
	for name, body := range tools {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// fakeModel adds a model whose file is weights to the catalog, puts a VAD
// model in place of den's, and serves both.
func fakeModel(t *testing.T, id string) {
	t.Helper()
	fake := func(id string) (Model, string) {
		weights := "weights of " + id
		sum := sha256.Sum256([]byte(weights))
		return Model{
			ID: id, Repo: "test/" + id, Revision: "abc", File: id + ".gguf",
			Size: int64(len(weights)), SHA256: hex.EncodeToString(sum[:]),
		}, weights
	}
	m, weights := fake(id)
	vad, vadWeights := fake("vad")

	catalog, oldVAD := Catalog, VAD
	Catalog = append(append([]Model(nil), Catalog...), m)
	VAD = vad
	t.Cleanup(func() { Catalog, VAD = catalog, oldVAD })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/test/" + id + "/resolve/abc/" + id + ".gguf":
			_, _ = io.WriteString(w, weights)
		case "/test/vad/resolve/abc/vad.gguf":
			_, _ = io.WriteString(w, vadWeights)
		case "/test/" + id + "/resolve/abc/corrupt":
			_, _ = io.WriteString(w, "something else")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	Hub = server.URL
}

func TestLocal(t *testing.T) {
	fakeTools(t)
	fakeModel(t, "tiny")

	dir := t.TempDir()
	cfg := config.Config{State: dir, VoiceModel: "tiny", VoiceLanguage: "en"}
	old := filepath.Join(dir, "models", "ggml-small-q8_0.bin")
	if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Text(context.Background(), cfg, "voice.ogg", []byte("hello")); err == nil || !strings.Contains(err.Error(), "not downloaded yet") {
		t.Fatalf("before the download: %v", err)
	}
	if err := Prepare(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("the replaced model is still there: %v", err)
	}
	if data, err := os.ReadFile(VADPath(cfg)); string(data) != "weights of vad" {
		t.Fatalf("the VAD model: %q, %v", data, err)
	}
	text, err := Text(context.Background(), cfg, "voice.ogg", []byte("hello"))
	if err != nil || text != "heard decoded hello lang=en model=weights of tiny" {
		t.Fatalf("Text = %q, %v", text, err)
	}

	cfg.VoiceLanguage = "auto"
	if text, _ := Text(context.Background(), cfg, "voice.ogg", []byte("hello")); text != "heard decoded hello lang=none model=weights of tiny" {
		t.Fatalf("auto passed a language: %q", text)
	}

	// The apps' WAV goes to the model as it is, not through opusdec.
	wav := []byte("RIFF....WAVE")
	if text, err := Text(context.Background(), cfg, "dictation.wav", wav); err != nil || text != "heard RIFF....WAVE lang=none model=weights of tiny" {
		t.Fatalf("WAV: %q, %v", text, err)
	}
}

func TestPrepareErrors(t *testing.T) {
	fakeModel(t, "tiny")
	dir := t.TempDir()

	cfg := config.Config{State: dir, VoiceModel: "small-q8_0"}
	if Ready(cfg) || !Ready(config.Config{VoiceModel: "tiny"}) {
		t.Fatal("Ready does not follow the catalog")
	}
	if err := Prepare(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "parakeet-v3") {
		t.Fatalf("unknown model: %v", err)
	}

	Catalog[len(Catalog)-1].File = "corrupt"
	cfg.VoiceModel = "tiny"
	if err := Prepare(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "do not match") {
		t.Fatalf("corrupt download: %v", err)
	}
	Catalog[len(Catalog)-1].File = "missing"
	if err := Prepare(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("missing model: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "models")); len(entries) != 0 {
		t.Fatalf("a failed download left files: %v", entries)
	}
}

// Package transcribe turns voice messages into text, either locally with
// transcribe.cpp or through a service with OpenAI's transcription API.
//
// Local transcription starts transcribe-cli for each message, so the model
// takes memory only while it works. The model is downloaded once into den's
// state when DEN_VOICE_MODEL names one from the catalog.
package transcribe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/proc"
)

// ErrNotConfigured means neither DEN_TRANSCRIBE_URL nor DEN_VOICE_MODEL is set.
var ErrNotConfigured = errors.New("no speech-to-text is set up")

// Hub is where models are downloaded from. Tests point it at a local server.
var Hub = "https://huggingface.co"

// timeout bounds one transcription, ten minutes of dictation on the
// slowest model and a small CPU included.
const timeout = 15 * time.Minute

// turns lets one local model run at a time: two at once could take twice
// the container's memory.
var turns = make(chan struct{}, 1)

// Ready says whether Text has a service or a model of the catalog to use.
func Ready(cfg config.Config) bool {
	if cfg.TranscribeURL != "" {
		return true
	}
	_, ok := Find(cfg.VoiceModel)
	return ok
}

// Text returns what audio says: Telegram's Ogg Opus or the apps' WAV, from
// a file called name. A service named by DEN_TRANSCRIBE_URL takes precedence
// over a local model.
func Text(ctx context.Context, cfg config.Config, name string, audio []byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	switch {
	case cfg.TranscribeURL != "":
		return remote(ctx, cfg, filepath.Base(name), audio)
	case cfg.VoiceModel != "":
		return local(ctx, cfg, audio)
	}
	return "", ErrNotConfigured
}

// ModelPath is where the local model lives once downloaded. The media skill
// finds it at the same place.
func ModelPath(cfg config.Config) string {
	return filepath.Join(cfg.State, "models", cfg.VoiceModel+".gguf")
}

func model(cfg config.Config) (Model, error) {
	m, ok := Find(cfg.VoiceModel)
	if !ok {
		return m, fmt.Errorf("DEN_VOICE_MODEL %q is not one of den's models: %s", cfg.VoiceModel, IDs())
	}
	return m, nil
}

// Prepare downloads the local model when it is set and missing, then
// deletes the models it replaced.
func Prepare(ctx context.Context, cfg config.Config) error {
	if cfg.VoiceModel == "" || cfg.TranscribeURL != "" {
		return nil
	}
	m, err := model(cfg)
	if err != nil {
		return err
	}
	path := ModelPath(cfg)
	if info, err := os.Stat(path); err != nil || info.Size() != m.Size {
		if err := download(ctx, m, path); err != nil {
			return err
		}
	}
	if err := removeOthers(path); err != nil {
		return err
	}
	// The VAD model lets the apps' dictation be heard while the user speaks.
	if info, err := os.Stat(VADPath(cfg)); err != nil || info.Size() != VAD.Size {
		return download(ctx, VAD, VADPath(cfg))
	}
	return nil
}

func download(ctx context.Context, m Model, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}

	log.Printf("transcribe: downloading the voice model %s (%d MB)", m.ID, m.Size>>20)
	url := Hub + "/" + m.Repo + "/resolve/" + m.Revision + "/" + m.File
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("downloading %s: %w", m.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading %s: HTTP %d", m.ID, resp.StatusCode)
	}

	part := path + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, sum), resp.Body)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil && (n != m.Size || hex.EncodeToString(sum.Sum(nil)) != m.SHA256) {
		err = fmt.Errorf("got %d bytes that do not match the pinned file", n)
	}
	if err == nil {
		err = os.Rename(part, path)
	}
	if err != nil {
		os.Remove(part)
		return fmt.Errorf("downloading %s: %w", m.ID, err)
	}
	log.Printf("transcribe: downloaded %s", m.ID)
	return nil
}

// removeOthers deletes every file in the models folder but keep, such as
// the model DEN_VOICE_MODEL named before.
func removeOthers(keep string) error {
	dir := filepath.Dir(keep)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if path == keep || e.IsDir() {
			continue
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		log.Printf("transcribe: deleted %s", e.Name())
	}
	return nil
}

// script reads the audio on stdin, converts Ogg Opus to the WAV
// transcribe-cli reads, and prints the transcript. The apps send WAV
// already. A language, when given, goes to the model.
const script = `set -eu
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cat > "$tmp/voice"
if [ "$(head -c 4 "$tmp/voice")" = RIFF ]; then
	mv "$tmp/voice" "$tmp/voice.wav"
else
	opusdec --quiet --rate 16000 "$tmp/voice" "$tmp/voice.wav"
fi
: > "$tmp/text"
transcribe-cli -q --threads "$2" --model "$3" ${1:+--language "$1"} --output "$tmp/text" "$tmp/voice.wav" >/dev/null
cat "$tmp/text"`

// local runs transcribe-cli as the agent.
func local(ctx context.Context, cfg config.Config, audio []byte) (string, error) {
	m, err := model(cfg)
	if err != nil {
		return "", err
	}
	file := ModelPath(cfg)
	if info, err := os.Stat(file); err != nil || info.Size() != m.Size {
		return "", fmt.Errorf("the voice model %s is not downloaded yet; den's log shows the download", m.ID)
	}
	// A model that knows one language or detects it ignores the hint.
	language := cfg.VoiceLanguage
	if language == "auto" {
		language = ""
	}

	cmd, err := proc.Command(ctx, cfg, "/bin/sh", "-c", script, "transcribe",
		language, strconv.Itoa(runtime.NumCPU()), file)
	if err != nil {
		return "", err
	}
	cmd.Stdin = bytes.NewReader(audio)

	select {
	case turns <- struct{}{}:
		defer func() { <-turns }()
	case <-ctx.Done():
		return "", fmt.Errorf("the voice model did not finish in %s", timeout)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	ooms := proc.OOMKills()
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("the voice model did not finish in %s", timeout)
		}
		if proc.OutOfMemory(err, ooms) {
			return "", fmt.Errorf("the voice model ran out of memory: the container has %s; a smaller DEN_VOICE_MODEL needs less", proc.MemoryLimit())
		}
		return "", fmt.Errorf("the voice model failed: %v: %s", err, clip(stderr.String()))
	}
	return strings.Join(strings.Fields(stdout.String()), " "), nil
}

// remote sends the audio, a file called name, to the service. A key in the
// secrets file transcribe_key is sent as a bearer token.
func remote(ctx context.Context, cfg config.Config, name string, audio []byte) (string, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, _ := form.CreateFormFile("file", name)
	_, _ = part.Write(audio)
	if cfg.TranscribeModel != "" {
		_ = form.WriteField("model", cfg.TranscribeModel)
	}
	if cfg.VoiceLanguage != "" && cfg.VoiceLanguage != "auto" {
		_ = form.WriteField("language", cfg.VoiceLanguage)
	}
	_ = form.WriteField("response_format", "json")
	_ = form.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.TranscribeURL, &body)
	if err != nil {
		return "", fmt.Errorf("bad DEN_TRANSCRIBE_URL: %w", err)
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	if key := secret(cfg); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("the service did not answer in %s", timeout)
		}
		return "", fmt.Errorf("the service is unreachable: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the service answered HTTP %d: %s", resp.StatusCode, clip(string(data)))
	}
	var result struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", fmt.Errorf("the service answered without a transcript: %s", clip(string(data)))
	}
	return strings.TrimSpace(result.Text), nil
}

func secret(cfg config.Config) string {
	data, err := os.ReadFile(filepath.Join(cfg.Secrets, "transcribe_key"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func clip(text string) string {
	text = strings.TrimSpace(text)
	if runes := []rune(text); len(runes) > 200 {
		return string(runes[len(runes)-200:])
	}
	return text
}

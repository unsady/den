package transcribe

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/unsady/den/internal/config"
)

func TestPause(t *testing.T) {
	s := func(from, to float64) [2]int { return [2]int{int(from * Rate), int(to * Rate)} }
	at := func(seconds float64) int { return int(seconds * Rate) }

	cases := []struct {
		name   string
		speech [][2]int
		n      int
		want   int
	}{
		{"the longest pause", [][2]int{s(0, 4), s(4.2, 6), s(6.8, 9)}, at(9), at(6.4)},
		{"not too early", [][2]int{s(0, 1), s(2, 6), s(6.2, 9)}, at(9), at(6.1)},
		{"silence at the end", [][2]int{s(0, 4), s(4.1, 8)}, at(9), at(8.5)},
		{"a breath at the end", [][2]int{s(0, 4), s(4.1, 8.8)}, at(9), at(4.05)},
		{"no pause", [][2]int{s(0, 9)}, at(9), 0},
		{"no speech", nil, at(9), 0},
	}
	for _, c := range cases {
		if got := pause(c.speech, c.n); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

// fakeDictationTools stands in a transcribe-cli that finds speech from 0 to
// 4 s and from 4.8 s on, and hears a WAV as its size in bytes.
func fakeDictationTools(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	script := `#!/bin/sh
while [ $# -gt 1 ]; do
	case "$1" in
	--model) model=$(cat "$2"); shift ;;
	--output) out=$2; shift ;;
	esac
	shift
done
if [ "$model" = "weights of vad" ]; then
	printf 'segment: 0 start=0 end=64000 t0=0 t1=4\nsegment: 1 start=76800 end=144000 t0=4.8 t1=9\n' > "$out"
else
	printf 'heard %s\n' "$(wc -c < "$1" | tr -d ' ')" > "$out"
fi
`
	if err := os.WriteFile(filepath.Join(bin, "transcribe-cli"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestDictation(t *testing.T) {
	fakeDictationTools(t)
	fakeModel(t, "tiny")
	cfg := config.Config{State: t.TempDir(), VoiceModel: "tiny"}
	if err := Prepare(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}

	d, err := Start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	second := make([]byte, Rate*2)
	for range 9 {
		if err := d.Add(second); err != nil {
			t.Fatal(err)
		}
	}

	// The first piece, up to the middle of the pause at 4.4 s, is heard
	// while the user speaks.
	deadline := time.Now().Add(5 * time.Second)
	for {
		d.mu.Lock()
		done := d.done
		d.mu.Unlock()
		if done == int(4.4*Rate) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("heard %d samples before the end", done)
		}
		time.Sleep(10 * time.Millisecond)
	}

	text, err := d.Finish(context.Background())
	want := "heard 140844 heard 147244" // 4.4 s and 4.6 s of 16-bit samples, with a header
	if err != nil || text != want {
		t.Fatalf("Finish = %q, %v; want %q", text, err, want)
	}
	if err := d.Add(second); err == nil {
		t.Fatal("audio after the end was taken")
	}
}

func TestDictationWithoutVAD(t *testing.T) {
	fakeDictationTools(t)
	fakeModel(t, "tiny")
	cfg := config.Config{State: t.TempDir(), VoiceModel: "tiny"}
	if err := Prepare(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(VADPath(cfg)); err != nil {
		t.Fatal(err)
	}

	d, err := Start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Add(make([]byte, 9*Rate*2)); err != nil {
		t.Fatal(err)
	}
	if err := d.Add([]byte{1}); err == nil {
		t.Fatal("half a sample was taken")
	}
	text, err := d.Finish(context.Background())
	if err != nil || text != "heard 288044" {
		t.Fatalf("Finish = %q, %v", text, err)
	}
}

func TestDictationCap(t *testing.T) {
	fakeDictationTools(t)
	fakeModel(t, "tiny")
	cfg := config.Config{State: t.TempDir(), VoiceModel: "tiny"}
	d, err := Start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		d.Cancel()
		<-d.over
	}()

	// A little past ten minutes is dropped, not refused.
	for _, n := range []int{longest*2 - 2, 6} {
		if err := d.Add(make([]byte, n)); err != nil {
			t.Fatal(err)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.pcm) != longest*2 {
		t.Fatalf("kept %d bytes, want %d", len(d.pcm), longest*2)
	}
}

func TestDictationNotConfigured(t *testing.T) {
	if _, err := Start(config.Config{}); err != ErrNotConfigured {
		t.Fatalf("Start: %v", err)
	}
}

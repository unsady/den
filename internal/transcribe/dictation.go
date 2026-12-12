package transcribe

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/proc"
)

// Rate is the sample rate of the audio a dictation takes: 16 kHz mono
// 16-bit little-endian PCM, what den's models read.
const Rate = 16000

const (
	// cutAfter is how much untranscribed speech a dictation gathers before
	// it looks for a pause to cut at.
	cutAfter = 8 * Rate
	// cutFrom keeps a cut this far from the last one, so a piece is not a
	// word or two.
	cutFrom = 3 * Rate
	// cutBy cuts the audio at the latest when no pause comes.
	cutBy = 30 * Rate
	// trailing is how much silence after the last speech counts as a pause:
	// shorter, the user may only be drawing breath.
	trailing = Rate / 2
	// longest caps a dictation at ten minutes: audio past it is dropped.
	longest = 10 * 60 * Rate
)

// VAD is the voice activity model that finds the pauses in a dictation.
var VAD = Model{
	ID:       "silero-vad-v6.2",
	Repo:     "handy-computer/silero-vad-v6.2-gguf",
	Revision: "a9b2d61c20ae4ddf3644edb34969e8185a485448",
	File:     "silero-vad-v6.2-F32.gguf",
	Size:     1_241_056,
	SHA256:   "0d871a800c420fdd5d1b17a3aea4296d1c39608f0ff4a9295eb76457eb1c88e6",
}

// VADPath is where the VAD model lives once downloaded, in a folder of its
// own so that a change of the voice model leaves it.
func VADPath(cfg config.Config) string {
	return filepath.Join(cfg.State, "models", "vad", VAD.ID+".gguf")
}

// Dictation transcribes audio as it comes: while the user speaks, each
// piece up to a pause goes to the model, so the end leaves only the last
// piece to hear.
type Dictation struct {
	cfg    config.Config
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	pcm      []byte // all the audio so far
	done     int    // samples transcribed
	texts    []string
	err      error
	finished bool

	wake chan struct{}
	over chan struct{}
}

// Start begins a dictation. The model is read ahead while the user speaks,
// so the first piece does not wait for the disk.
func Start(cfg config.Config) (*Dictation, error) {
	if !Ready(cfg) {
		return nil, ErrNotConfigured
	}
	// Each piece has Text's own deadline; the dictation lasts till Finish
	// or Cancel.
	ctx, cancel := context.WithCancel(context.Background())
	d := &Dictation{cfg: cfg, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), over: make(chan struct{})}
	if cfg.TranscribeURL == "" {
		go warm(ModelPath(cfg))
	}
	go d.work()
	return d, nil
}

// warm reads the model file, so its pages are in memory when the model
// maps it.
func warm(path string) {
	if f, err := os.Open(path); err == nil {
		_, _ = io.Copy(io.Discard, f)
		f.Close()
	}
}

// Add appends PCM audio to the dictation.
func (d *Dictation) Add(pcm []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.finished {
		return errors.New("the dictation is over")
	}
	if d.err != nil {
		return d.err
	}
	if len(pcm)%2 != 0 {
		return errors.New("the audio holds half a sample: it must be 16-bit PCM")
	}
	// Audio past ten minutes is dropped: an app stops about then, and a
	// little over is no reason to lose the rest.
	pcm = pcm[:min(len(pcm), max(0, longest*2-len(d.pcm)))]
	d.pcm = append(d.pcm, pcm...)
	d.poke()
	return nil
}

// Finish ends the audio and returns all it says, once the last piece is
// heard.
func (d *Dictation) Finish(ctx context.Context) (string, error) {
	d.mu.Lock()
	d.finished = true
	d.poke()
	d.mu.Unlock()

	select {
	case <-d.over:
	case <-ctx.Done():
		d.Cancel()
		return "", ctx.Err()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return "", d.err
	}
	return strings.Join(d.texts, " "), nil
}

// Cancel drops the dictation and stops the model.
func (d *Dictation) Cancel() {
	d.cancel()
}

func (d *Dictation) poke() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// work transcribes each piece once a pause ends it, and the rest at the
// end.
func (d *Dictation) work() {
	defer close(d.over)
	defer d.cancel()
	for {
		select {
		case <-d.wake:
		case <-d.ctx.Done():
			d.fail(d.ctx.Err())
			return
		}

		for {
			d.mu.Lock()
			pcm, done, finished := d.pcm, d.done, d.finished
			d.mu.Unlock()

			pending := pcm[done*2:]
			end := 0
			switch {
			case finished:
				end = len(pending) / 2
			case len(pending)/2 >= cutAfter:
				var err error
				if end, err = d.cut(pending); err != nil {
					d.fail(err)
					return
				}
			}
			if end == 0 {
				break
			}

			text, err := Text(d.ctx, d.cfg, "dictation.wav", Wav(pending[:end*2]))
			if err != nil {
				d.fail(err)
				return
			}
			d.mu.Lock()
			if text != "" {
				d.texts = append(d.texts, text)
			}
			d.done += end
			d.mu.Unlock()
			if finished {
				return
			}
		}

		d.mu.Lock()
		finished := d.finished && d.done*2 == len(d.pcm)
		d.mu.Unlock()
		if finished {
			return
		}
	}
}

func (d *Dictation) fail(err error) {
	d.mu.Lock()
	if d.err == nil {
		d.err = err
	}
	d.mu.Unlock()
}

// cut finds where to end the next piece of pending audio: in the longest
// pause past cutFrom, or at cutBy when there is none. 0 means wait for
// more. Without the VAD model, nothing is cut before the end.
func (d *Dictation) cut(pending []byte) (int, error) {
	n := len(pending) / 2
	if _, err := os.Stat(VADPath(d.cfg)); err != nil {
		return 0, nil
	}
	speech, err := segments(d.ctx, d.cfg, Wav(pending))
	if err != nil {
		return 0, err
	}
	if at := pause(speech, n); at > 0 {
		return at, nil
	}
	if n >= cutBy {
		return cutBy, nil
	}
	return 0, nil
}

// pause picks the middle of the longest pause between the stretches of
// speech in n samples that starts past cutFrom, or 0. Silence after the
// last speech counts once it lasts trailing.
func pause(speech [][2]int, n int) int {
	best, at := 0, 0
	consider := func(from, to int) {
		if mid := (from + to) / 2; mid >= cutFrom && to-from > best {
			best, at = to-from, mid
		}
	}
	for i := 1; i < len(speech); i++ {
		consider(speech[i-1][1], speech[i][0])
	}
	if len(speech) == 0 {
		return 0
	}
	if last := speech[len(speech)-1][1]; n-last >= trailing {
		consider(last, n)
	}
	return at
}

var segmentLine = regexp.MustCompile(`segment: \d+ start=(\d+) end=(\d+)`)

// vadScript reads a WAV on stdin and prints the stretches of speech the
// VAD model finds in it.
const vadScript = `set -eu
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cat > "$tmp/voice.wav"
: > "$tmp/speech"
transcribe-cli -q --threads "$1" --model "$2" --output "$tmp/speech" "$tmp/voice.wav" >/dev/null
cat "$tmp/speech"`

// segments runs the VAD model over a WAV and returns its stretches of
// speech, in samples.
func segments(ctx context.Context, cfg config.Config, wav []byte) ([][2]int, error) {
	cmd, err := proc.Command(ctx, cfg, "/bin/sh", "-c", vadScript, "vad", strconv.Itoa(runtime.NumCPU()), VADPath(cfg))
	if err != nil {
		return nil, err
	}
	cmd.Stdin = bytes.NewReader(wav)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("the voice activity model failed: %v: %s", err, clip(stderr.String()))
	}

	var speech [][2]int
	lines := bufio.NewScanner(&stdout)
	for lines.Scan() {
		if m := segmentLine.FindStringSubmatch(lines.Text()); m != nil {
			start, _ := strconv.Atoi(m[1])
			end, _ := strconv.Atoi(m[2])
			speech = append(speech, [2]int{start, end})
		}
	}
	return speech, nil
}

// Wav wraps 16 kHz mono 16-bit PCM in a WAV header.
func Wav(pcm []byte) []byte {
	var b bytes.Buffer
	b.Grow(44 + len(pcm))
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+len(pcm)))
	b.WriteString("WAVEfmt ")
	// PCM, one channel, the byte rate, two bytes a sample, 16 bits.
	for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(Rate), uint32(Rate * 2), uint16(2), uint16(16)} {
		_ = binary.Write(&b, binary.LittleEndian, v)
	}
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(pcm)))
	b.Write(pcm)
	return b.Bytes()
}

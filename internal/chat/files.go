package chat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/unsady/den/internal/notify"
	"github.com/unsady/den/internal/proc"
	"github.com/unsady/den/internal/transcribe"
)

// Photos, voice messages, and files the user sends.

// receiveFile saves a photo or document and queues a message that names it.
func (c *Chat) receiveFile(ctx context.Context, telegram *notify.Telegram, m notify.Message) {
	if m.File.Size > notify.MaxDownload {
		c.send(ctx, telegram, "Could not save the file: "+notify.ErrTooLarge.Error()+".")
		return
	}
	path, data, err := c.saveFile(ctx, telegram, m)
	if err != nil {
		log.Printf("chat: file: %v", err)
		c.send(ctx, telegram, "Could not save the file: "+err.Error()+".")
		return
	}

	// The user's words come first and den's note about the file after them.
	var e entry
	switch {
	case m.File.Photo:
		e = entry{text: "[The user sent a photo, attached and saved at " + path + "]", image: path, file: kept("photo.jpg", data)}
	case m.File.Voice:
		e = c.voice(ctx, path, data)
	default:
		name := m.File.Name
		if name == "" {
			name = filepath.Base(path)
		}
		e = entry{text: "[The user sent a file, saved at " + path + "]", file: kept(name, data)}
	}
	if caption := strings.TrimSpace(m.Text); caption != "" {
		e.text = caption + "\n" + e.text
		if e.file != nil {
			e.shown = caption
		} else {
			e.shown = caption + "\n" + e.shown
		}
	}
	e.text = quoted(m, e.text)
	if m.Group != "" {
		c.hold(ctx, telegram, m, e)
		return
	}
	c.queue(ctx, telegram, m, e)
}

// kept is a file the user sent, for den to keep for the app.
func kept(name string, data []byte) *Upload {
	return &Upload{Upload: notify.Upload{Name: name, Data: data}}
}

// album is the files of one album saved so far, and the first message,
// which a reply and the 👀 go by.
type album struct {
	first   notify.Message
	entries []entry
	timer   *time.Timer
}

// albumWait is how long the chat waits for the next file of an album.
const albumWait = 2 * time.Second

// hold keeps a file of an album, so the album reaches the agent as one
// message once no more files come. Telegram sends an album's files as
// messages of their own, which might reach den in different batches.
func (c *Chat) hold(ctx context.Context, telegram *notify.Telegram, m notify.Message, e entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.albums == nil {
		c.albums = map[string]*album{}
	}
	a := c.albums[m.Group]
	if a == nil {
		a = &album{first: m}
		c.albums[m.Group] = a
	}
	a.entries = append(a.entries, e)
	if a.timer != nil {
		a.timer.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(albumWait, func() {
		c.mu.Lock()
		// A file that came as this timer fired set a later one.
		if a.timer != timer {
			c.mu.Unlock()
			return
		}
		delete(c.albums, m.Group)
		c.mu.Unlock()
		c.queue(ctx, telegram, a.first, a.entries...)
	})
	a.timer = timer
}

// voice is a voice message saved at path: the agent reads its transcript,
// or why there is none, and the apps show the transcript.
func (c *Chat) voice(ctx context.Context, path string, data []byte) entry {
	text, err := transcribe.Text(ctx, c.cfg, path, data)
	saved := "[The user sent a voice message, saved at " + path + ". "
	switch {
	case errors.Is(err, transcribe.ErrNotConfigured):
		return entry{text: saved + "den has no speech-to-text set up, so there is no transcript.]", shown: "🎙 Voice message"}
	case err != nil:
		log.Printf("chat: transcribe: %v", err)
		return entry{text: saved + "Transcribing it failed: " + err.Error() + "]", shown: "🎙 Voice message"}
	case text == "":
		return entry{text: saved + "The transcript is empty.]", shown: "🎙 Voice message"}
	}
	return entry{
		text:  text + "\n[The user said this in a voice message, saved at " + path + "; the text is its transcript.]",
		shown: "🎙 " + text,
	}
}

// saveFile downloads the file into the day's inbox folder and returns its
// path and contents.
func (c *Chat) saveFile(ctx context.Context, telegram *notify.Telegram, m notify.Message) (string, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	var data bytes.Buffer
	if err := telegram.Download(ctx, m.File.ID, &data); err != nil {
		return "", nil, err
	}

	contents := data.Bytes()
	path, err := c.writeFile(ctx, fmt.Sprintf("%d-%s", m.ID, fileName(m.File)), contents)
	return path, contents, err
}

// writeFile writes contents as name in the day's inbox folder and returns
// its path. The agent writes the file, so a link the agent planted in the
// inbox cannot make den write where the agent cannot.
func (c *Chat) writeFile(ctx context.Context, name string, contents []byte) (string, error) {
	dir := filepath.Join(c.cfg.Inbox, time.Now().Format("2006-01-02"))
	cmd, err := proc.Command(ctx, c.cfg, "/bin/sh", "-c", `set -C; umask 077; mkdir -p -- "$1" && cat > "$1/$2"`, "save", dir, name)
	if err != nil {
		return "", err
	}

	cmd.Stdin = bytes.NewReader(contents)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("writing %s: %v: %s", name, err, strings.TrimSpace(string(out)))
	}
	return filepath.Join(dir, name), nil
}

// fileName keeps a document's name readable and safe as one path element.
func fileName(f *notify.File) string {
	if f.Photo {
		return "photo.jpg"
	}
	if f.Voice {
		return "voice.ogg"
	}
	var b strings.Builder
	for _, r := range filepath.Base(f.Name) {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r), r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	name := strings.TrimLeft(b.String(), ".")
	if runes := []rune(name); len(runes) > 100 {
		name = string(runes[len(runes)-100:])
	}
	if name == "" {
		return "file"
	}
	return name
}

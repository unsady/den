// Package logfile keeps den's log in its state, so it outlives the
// container, in a few files of bounded size.
package logfile

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
)

// Dir is the state's folder for the log.
const Dir = "logs"

// Name is the current log file; older ones end in .1, .2.
const Name = "den.log"

// Files are how many files the log keeps, and Size how large one grows
// before the next starts.
const (
	Files = 3
	Size  = 10 << 20
)

// Writer appends to the log, starting a new file once one is full.
type Writer struct {
	mu   sync.Mutex
	path string
	size int64
	max  int64
	f    *os.File
	// crash says that the runtime writes a crash to the current file.
	crash bool
}

// Open opens the log in the state folder.
func Open(state string) (*Writer, error) {
	return open(filepath.Join(state, Dir, Name), Size)
}

func open(path string, max int64) (*Writer, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	w := &Writer{path: path, max: max}
	return w, w.reopen()
}

func (w *Writer) reopen() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	w.f, w.size = f, info.Size()
	if w.crash {
		return debug.SetCrashOutput(f, debug.CrashOptions{})
	}
	return nil
}

// CatchCrashes has the runtime write a crash, such as a panic, to the log,
// which the process cannot do itself.
func (w *Writer) CatchCrashes() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.crash = true
	return debug.SetCrashOutput(w.f, debug.CrashOptions{})
}

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.size > 0 && w.size+int64(len(p)) > w.max {
		if err := w.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

// rotate moves each file one older, dropping the oldest, and starts a new
// one. The caller holds mu.
func (w *Writer) rotate() error {
	w.f.Close()
	for i := Files - 1; i > 0; i-- {
		from := w.path
		if i > 1 {
			from = fmt.Sprintf("%s.%d", w.path, i-1)
		}
		os.Rename(from, fmt.Sprintf("%s.%d", w.path, i))
	}
	return w.reopen()
}

// Paths are the log's files in the state folder, the oldest first.
func Paths(state string) []string {
	path := filepath.Join(state, Dir, Name)
	var paths []string
	for i := Files - 1; i > 0; i-- {
		paths = append(paths, fmt.Sprintf("%s.%d", path, i))
	}
	return append(paths, path)
}

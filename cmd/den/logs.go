package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"syscall"

	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/logfile"
)

// logsCommand prints den's log, the oldest first, or with -f its end and
// what comes after.
func logsCommand(cfg config.Config, args []string) error {
	paths := logfile.Paths(cfg.State)
	if len(args) == 1 && args[0] == "-f" {
		tail, err := exec.LookPath("tail")
		if err != nil {
			return err
		}
		return syscall.Exec(tail, []string{"tail", "-n", "50", "-F", paths[len(paths)-1]}, os.Environ())
	}
	if len(args) > 0 {
		return errors.New("usage: den logs [-f]")
	}
	for _, path := range paths {
		f, err := os.Open(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, err = io.Copy(os.Stdout, f)
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

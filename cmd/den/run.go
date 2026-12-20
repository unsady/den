package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/unsady/den/internal/client"
	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/daemon"
)

// runCommand runs a command in den's background, so the agent's turn need
// not wait for it: den tells the agent's session when it ends.
func runCommand(cfg config.Config, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "stop":
			if len(args) != 2 {
				return errors.New("usage: den run stop <id>")
			}
			if err := client.New(cfg).Do(http.MethodPost, "/run/stop", map[string]string{"id": args[1]}, nil); err != nil {
				return err
			}
			fmt.Println("Stopping it: den tells you in a new message that starts with [den: when it has stopped.")
			return nil
		case "ls", "list":
			var runs []daemon.RunInfo
			if err := client.New(cfg).Do(http.MethodGet, "/run", nil, &runs); err != nil {
				return err
			}
			for _, r := range runs {
				fmt.Printf("%s  since %s  %s\n", r.ID, r.Started.Local().Format("15:04"), r.Command)
			}
			return nil
		case "--":
			args = args[1:]
		}
	}
	if len(args) == 0 {
		return errors.New("usage: den run <command>")
	}

	command := strings.Join(args, " ")
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	var reply daemon.RunReply
	req := daemon.RunRequest{Command: command, Dir: dir, Session: os.Getenv("DEN_SESSION")}
	if err := client.New(cfg).Wait(time.Minute).Do(http.MethodPost, "/run", req, &reply); err != nil {
		return fmt.Errorf("not run: %w", err)
	}
	if reply.Here {
		cmd := exec.Command("bash", "-c", command)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		return cmd.Run()
	}
	fmt.Printf("den runs this in its background as run %s, with its output in %s. Do not wait for it or check on it: when it ends, den tells you in a new message that starts with [den:, and you carry on from there. If you have nothing else for the user, reply with exactly SILENT.\n", reply.ID, reply.Log)
	return nil
}

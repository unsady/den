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
				fmt.Printf("%s  since %s  %s\n", r.ID, r.Started.Local().Format("15:04"), r.Title)
			}
			return nil
		case "--":
			args = args[1:]
		}
	}
	if len(args) < 2 {
		return errors.New("usage: den run <title> <command>, where the title says in a few words what it does")
	}

	// The title is what the user sees of the run. After it, one argument
	// is a script, as the agent wrote it; several are a command and its
	// arguments, which bash must get as they are.
	title, args := args[0], args[1:]
	command := args[0]
	if len(args) > 1 {
		command = shellJoin(args)
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	var reply daemon.RunReply
	req := daemon.RunRequest{Title: title, Command: command, Dir: dir, Session: os.Getenv("DEN_SESSION")}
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

// shellJoin quotes each argument that bash would change, and joins them.
func shellJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		if arg != "" && strings.Trim(arg, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./=:@%+,-") == "" {
			quoted[i] = arg
			continue
		}
		quoted[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

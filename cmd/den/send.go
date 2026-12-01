package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/unsady/den/internal/client"
	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/daemon"
	"github.com/unsady/den/internal/notify"
	"github.com/unsady/den/internal/widget"
)

// quietCommand is what is left of den quiet, which skills written before
// SILENT came back may still run: it tells the agent the way that works.
// TODO(2026-12-31): drop it once tidy has rewritten those skills.
func quietCommand() error {
	fmt.Println("den quiet is gone: to send nothing, reply with exactly SILENT.")
	return nil
}

func rememberedCommand(cfg config.Config, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("remembered takes one line in quotes")
	}
	session := os.Getenv("DEN_SESSION")
	if session == "" {
		return fmt.Errorf("remembered needs DEN_SESSION, which den sets for the agent's commands")
	}

	req := daemon.RememberedRequest{Session: session, Text: args[0]}
	if err := client.New(cfg).Do(http.MethodPost, "/remembered", req, nil); err != nil {
		return err
	}
	fmt.Println("noted")
	return nil
}

func sendCommand(cfg config.Config, args []string) error {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	caption := fs.String("caption", "", "text under the file")
	source := fs.String("source", "", "the http(s) page the file came from")
	widgetFile := fs.String("widget", "", "a JSON file that describes the file for the app to draw itself, such as a chart's data")
	rest, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return fmt.Errorf("send needs one file")
	}

	if err := daemon.CheckSource(*source); err != nil {
		return err
	}

	data, err := os.ReadFile(rest[0])
	if err != nil {
		return err
	}
	if len(data) > notify.MaxUpload {
		return fmt.Errorf("%s is over Telegram's 50 MB limit for bots", rest[0])
	}
	req := daemon.SendRequest{Name: filepath.Base(rest[0]), Caption: *caption, Source: *source, Data: data, Session: os.Getenv("DEN_SESSION")}
	if *widgetFile != "" {
		spec, err := os.ReadFile(*widgetFile)
		if err != nil {
			return err
		}
		if req.Widget, err = widget.Check(spec); err != nil {
			return err
		}
	}
	var answer daemon.SendReply
	if err := client.New(cfg).Do(http.MethodPost, "/send", req, &answer); err != nil {
		return err
	}
	fmt.Println(sent(data, req.Widget != nil, answer.Replaced, req.Name))
	return nil
}

// sent says the file went, and whether it took the place of one of the
// same name, and reminds the agent, which reads it, that a picture of a
// chart goes with its data: a recipe of its own may have left the data out.
func sent(data []byte, widget, replaced bool, name string) string {
	text := "sent"
	if replaced {
		text += fmt.Sprintf(". It replaced the %s you sent earlier this turn, so the user gets only this one; send a different file under another name", name)
	}
	if widget || !strings.HasPrefix(http.DetectContentType(data), "image/") {
		return text
	}
	return text + ". If it was a line or bar chart, send its data with --widget too next time, as the charts skill says, so the den app draws it."
}

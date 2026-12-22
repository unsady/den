package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"time"

	"github.com/unsady/den/internal/approve"
	"github.com/unsady/den/internal/claude"
	"github.com/unsady/den/internal/client"
	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/daemon"
	"github.com/unsady/den/internal/fxsettings"
	"github.com/unsady/den/internal/mapper"
	"github.com/unsady/den/internal/models"
)

// mapCommand asks a model about each line of a JSONL file in its own short
// request.
func mapCommand(cfg config.Config, args []string) error {
	fs := flag.NewFlagSet("map", flag.ContinueOnError)
	prompt := fs.String("p", "", "the instructions for every item, or @file to read them")
	questions := fs.String("questions", "", "typed questions for every item, as JSON or @file, for a decision model that den about lists")
	model := fs.String("model", "", "provider/model, or a model of fx's provider; fx's model when empty")
	out := fs.String("out", "", "where to write the answers; <items>.out.jsonl when empty")
	workers := fs.Int("workers", 4, fmt.Sprintf("how many items to ask about at once, up to %d", maxWorkers))
	effort := fs.String("effort", "", "the model's reasoning effort, such as none or low; the provider's default when empty, low for Codex")
	resume := fs.Bool("resume", false, "keep the answers already in the output file and ask only for the rest")
	run := fs.String("run", "", "set by den when it runs a run the user allowed")
	rest, err := parse(fs, args)
	if err != nil {
		return err
	}
	provider, err := mapProvider(fxsettings.Path(cfg), *model)
	if err != nil {
		return err
	}

	// The title, first, is what the user sees of the run.
	if len(rest) != 2 || strings.TrimSpace(rest[0]) == "" {
		return errors.New("map needs a title that says in a few words what the run does, then one JSONL file of items")
	}
	title, items := rest[0], rest[1]

	var instructions string
	var typed json.RawMessage
	if _, ok := models.Decides(provider.name); ok {
		if *questions == "" || *prompt != "" {
			return errors.New("a decision model takes --questions instead of -p")
		}
		if typed, instructions, err = mapQuestions(*questions); err != nil {
			return err
		}
	} else {
		if *prompt == "" || *questions != "" {
			return errors.New("map needs -p with the instructions; --questions works only with a decision model, which den about lists")
		}
		if instructions, err = readArg(*prompt); err != nil {
			return err
		}
	}

	if *workers > maxWorkers {
		fmt.Fprintf(os.Stderr, "den map runs at most %d items at once.\n", maxWorkers)
		*workers = maxWorkers
	}
	// Each item runs its own claude, and den's container holds two.
	if provider.name == claude.Provider && *workers > claudeWorkers {
		fmt.Fprintf(os.Stderr, "den map asks Claude about at most %d items at once.\n", claudeWorkers)
		*workers = claudeWorkers
	}

	data, err := os.ReadFile(items)
	if err != nil {
		return err
	}
	if *out == "" {
		*out = strings.TrimSuffix(items, ".jsonl") + ".out.jsonl"
	}

	// Every run spends the user's subscription or money, so the user
	// allows it first, or allowed this model for good. When den has to ask,
	// the command does not wait: den runs it again once the user allows it,
	// and tells the agent what came of it.
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	ask := daemon.MapRequest{
		Title:        title,
		Provider:     provider.name,
		Model:        provider.model,
		Effort:       *effort,
		Workers:      *workers,
		File:         items,
		Instructions: instructions,
		Args:         args,
		Dir:          dir,
		Session:      os.Getenv("DEN_SESSION"),
		Run:          *run,
	}
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) > 0 {
			ask.Items++
		}
	}
	var answer daemon.MapReply
	if err := client.New(cfg).Wait(2*time.Minute).Do(http.MethodPost, "/map", ask, &answer); err != nil {
		return fmt.Errorf("not run: %w", err)
	}
	switch {
	case answer.Waiting:
		fmt.Println("waiting for the user: den runs it once they allow it, and shows them how far it is. " + approve.Quiet)
		return nil
	case answer.Started:
		fmt.Println("den runs this in its background and shows the user how far it is. Do not run it again, wait, or check its output: den tells you what came of it in a new message that starts with [den:, and you carry on from there. If you have nothing else for the user, reply with exactly SILENT.")
		return nil
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	opts := mapper.Options{
		Provider:     provider.name,
		Model:        provider.model,
		Effort:       *effort,
		Instructions: instructions,
		Questions:    typed,
		Workers:      *workers,
		Resume:       *resume,
		Wait:         5 * time.Second,
		Progress:     mapProgress(cfg, *run),
		Every:        10 * time.Second,
	}
	// A run in den's background tells den how far it is; den quotes its
	// output to the agent, which needs only the result.
	if *run == "" {
		fmt.Fprintf(os.Stderr, "Asking %s/%s about each item of %s…\n", provider.name, provider.model, items)
	}
	sum, err := mapper.Run(ctx, opts, bytes.NewReader(data), *out)
	printMapSummary(os.Stdout, *out, provider, sum)
	return err
}

// readArg reads @file or @- for stdin, or returns arg as it is.
func readArg(arg string) (string, error) {
	path, ok := strings.CutPrefix(arg, "@")
	if !ok {
		return arg, nil
	}
	if path == "-" {
		data, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		return string(data), err
	}
	data, err := os.ReadFile(path)
	return string(data), err
}

// mapQuestions reads typed questions, an object of questions by name,
// and describes them for the user's question about the run: their names on
// the first line, then the questions.
func mapQuestions(arg string) (json.RawMessage, string, error) {
	text, err := readArg(arg)
	if err != nil {
		return nil, "", err
	}
	var questions map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &questions); err != nil || len(questions) == 0 {
		return nil, "", errors.New(`--questions takes a JSON object of questions by name, such as {"verdict": {"type": "choice", "criteria": {"yes": "...", "no": "..."}}}`)
	}
	names := slices.Sorted(maps.Keys(questions))
	var compact bytes.Buffer
	json.Compact(&compact, []byte(text))
	return json.RawMessage(compact.Bytes()), "Questions: " + strings.Join(names, ", ") + "\n" + text, nil
}

// mapProgress prints how far a run is for the agent, and has den show it
// under the step in the user's chat.
func mapProgress(cfg config.Config, run string) func(mapper.Status) {
	return func(s mapper.Status) {
		// A run in den's background shows in den's message about runs.
		if run != "" {
			_ = client.New(cfg).Wait(5*time.Second).Do(http.MethodPost, "/progress", daemon.ProgressRequest{Run: run, Done: s.Done, Total: s.Total, Failed: s.Failed}, nil)
			return
		}
		fmt.Fprintf(os.Stderr, "den map: %d of %d done, %d failed, $%.4f so far\n", s.Done, s.Total, s.Failed, s.Cost)
		text := fmt.Sprintf("🗂 %d of %d items", s.Done, s.Total)
		if s.Failed > 0 {
			text += fmt.Sprintf(", %d failed", s.Failed)
		}
		chatNote(cfg, text)
	}
}

// chatNote shows text under the running step in the user's chat, when the
// chat's agent runs this command.
func chatNote(cfg config.Config, text string) {
	session := os.Getenv("DEN_SESSION")
	if session == "" {
		return
	}
	// The chat is a nicety: a daemon that is away does not stop the run.
	_ = client.New(cfg).Wait(5*time.Second).Do(http.MethodPost, "/progress", daemon.ProgressRequest{Session: session, Text: text}, nil)
}

// maxWorkers bounds how many requests one run sends at once, so a provider
// does not refuse them as too many.
const maxWorkers = 8

// claudeWorkers bounds a run on a Claude subscription, whose every request
// runs a claude command of about 230 MB.
const claudeWorkers = 2

type mapTarget struct {
	name, model string
}

// subscriptions are the subscriptions den signs in to itself, with a model
// to name in an example.
var subscriptions = []struct{ name, title, example string }{
	{"codex", "Codex", "gpt-6-luna"},
	{"grok", "Grok", "grok-4.5"},
	{claude.Provider, "Claude", "haiku"},
}

// mapProvider picks the provider and model from fx's settings: those den
// proxies with the chat completions API. A subscription serves only when
// named with its model, so a run does not spend the subscription on its
// strongest model by default.
func mapProvider(settingsPath, model string) (mapTarget, error) {
	// A decision model's provider is no provider of fx's: den map alone
	// asks it.
	if p, m, _ := strings.Cut(model, "/"); p != "" {
		if def, ok := models.Decides(p); ok {
			return mapTarget{p, cmp.Or(m, def)}, nil
		}
	}

	for _, sub := range subscriptions {
		if m, ok := strings.CutPrefix(model, sub.name+"/"); ok {
			if m == "" {
				return mapTarget{}, fmt.Errorf("name the %s model, such as --model %s/%s; `fx models` lists them", sub.title, sub.name, sub.example)
			}
			return mapTarget{sub.name, m}, nil
		}
	}

	var settings struct {
		Provider  string            `json:"provider"`
		Models    map[string]string `json:"models"`
		Providers map[string]struct {
			BaseURL  string `json:"base_url"`
			Protocol string `json:"protocol"`
		} `json:"providers"`
	}
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		return mapTarget{}, fmt.Errorf("reading fx's settings: %v", err)
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return mapTarget{}, fmt.Errorf("%s: %v", settingsPath, err)
	}

	var usable []string
	for name, p := range settings.Providers {
		if name != claude.Provider && p.Protocol == "openai-chat-completions" && strings.HasPrefix(p.BaseURL, "http://"+models.Proxy+"/") {
			usable = append(usable, name)
		}
	}
	slices.Sort(usable)
	if len(usable) == 0 {
		return mapTarget{}, errors.New("den map needs a provider signed in with den login, such as opencode-go, or a subscription's model named with --model, such as codex/gpt-6-luna, grok/grok-4.5, or claude/haiku")
	}

	name := settings.Provider
	p, m, named := strings.Cut(model, "/")
	named = named && settings.Providers[p].BaseURL != ""
	if named {
		name, model = p, m
	}
	if !slices.Contains(usable, name) {
		if named {
			return mapTarget{}, fmt.Errorf("den map works with %s, not %s", strings.Join(usable, ", "), name)
		}
		// fx's own provider may be a subscription den cannot map with.
		name = usable[0]
	}
	if model == "" {
		model = settings.Models[name]
	}
	if model == "" {
		return mapTarget{}, fmt.Errorf("fx has no model for %s; pass --model %s/<model>", name, name)
	}
	return mapTarget{name, model}, nil
}

func printMapSummary(w io.Writer, out string, t mapTarget, sum mapper.Summary) {
	fmt.Fprintf(w, "%s/%s answered %d of %d items in %.1f min", t.name, t.model, sum.Answered, sum.Items, sum.Minutes)
	if sum.Kept > 0 {
		fmt.Fprintf(w, " (%d kept from before)", sum.Kept)
	}
	fmt.Fprintf(w, "; %d failed.\n", sum.Failed)
	fmt.Fprintf(w, "Tokens: %d in (%d cached), %d out", sum.Input, sum.Cached, sum.Output)
	if sum.Cost > 0 {
		fmt.Fprintf(w, "; about $%.4f at list price", sum.Cost)
	}
	fmt.Fprintln(w, ".")

	keys := make([]string, 0, len(sum.Values))
	for k := range sum.Values {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		counts := sum.Values[k]
		vals := make([]string, 0, len(counts))
		for v := range counts {
			vals = append(vals, v)
		}
		slices.SortFunc(vals, func(a, b string) int { return counts[b] - counts[a] })
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = fmt.Sprintf("%s %d", v, counts[v])
		}
		fmt.Fprintf(w, "%s: %s\n", k, strings.Join(parts, ", "))
	}
	fmt.Fprintf(w, "Answers: %s\n", out)
}

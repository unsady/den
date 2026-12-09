// Command bench runs den's agent on made-up data and grades its answers.
//
//	go run ./bench recall --model claude/sonnet --model claude/haiku --runs 3
//
// Each run gets a fresh container from an image of this checkout, with the
// scenario's fixture as the agent's home, a clock that reads evening, and no
// secret but the model keys in --secrets. The message goes through the app
// API, as the apps send it. Results go under bench/runs.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

func run() error {
	args := os.Args[1:]
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: go run ./bench <scenario> --model provider/model [--runs n] [--case name] [-j n]")
	}
	name, args := args[0], args[1:]

	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	var models, only list
	fs.Var(&models, "model", "a model to run, as provider/model; repeat for more")
	fs.Var(&only, "case", "run only this case; repeat for more")
	runs := fs.Int("runs", 1, "runs of each case on each model")
	jobs := fs.Int("j", 1, "runs at once, each in its own container")
	image := fs.String("image", "", "the den image to run; empty builds den-bench from this checkout")
	home, _ := os.UserHomeDir()
	secrets := fs.String("secrets", filepath.Join(home, ".config", "den", "bench"), "a folder of model keys: claude, or provider_<id> as in den's secrets")
	timeout := fs.Duration("timeout", 10*time.Minute, "how long a turn may take")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(models) == 0 {
		return errors.New("name a model with --model provider/model")
	}

	root, err := repoRoot()
	if err != nil {
		return err
	}
	sc, err := loadScenario(filepath.Join(root, "bench", "scenarios", name+".json"))
	if err != nil {
		return err
	}
	if len(only) > 0 {
		sc.Cases = slices.DeleteFunc(sc.Cases, func(c Case) bool { return !slices.Contains(only, c.Name) })
		if len(sc.Cases) == 0 {
			return fmt.Errorf("%s has no case %s", name, only.String())
		}
	}
	keys, err := loadKeys(*secrets)
	if err != nil {
		return err
	}
	for _, m := range models {
		provider, _, ok := strings.Cut(m, "/")
		if !ok {
			return fmt.Errorf("model %q is not provider/model", m)
		}
		if _, ok := keys[provider]; !ok {
			return fmt.Errorf("no key for %s in %s", provider, *secrets)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	e := pickEngine()
	if err := os.MkdirAll(filepath.Join(root, "bench", "runs"), 0o755); err != nil {
		return err
	}
	if *image == "" {
		*image = "den-bench:latest"
		fmt.Printf("building %s from %s\n", *image, root)
		if out, err := e.command(ctx, "build", "-t", *image, root).CombinedOutput(); err != nil {
			return fmt.Errorf("build: %v\n%s", err, lastLines(string(out), 20))
		}
	}

	// Runs at once on two images, such as two prompts, keep apart.
	tag := strings.NewReplacer("/", "_", ":", "_").Replace(*image)
	out, err := os.MkdirTemp(filepath.Join(root, "bench", "runs"), time.Now().Format("20060102-150405")+"-"+name+"-"+tag+"-")
	if err != nil {
		return err
	}
	fixture := filepath.Join(root, "bench", "fixtures", sc.Fixture)
	attachments := filepath.Join(root, "bench", "attachments")

	type task struct {
		c     Case
		model string
		n     int
	}
	var tasks []task
	for _, c := range sc.Cases {
		for _, m := range models {
			for n := 1; n <= *runs; n++ {
				tasks = append(tasks, task{c, m, n})
			}
		}
	}

	var (
		mu      sync.Mutex
		results []Result
		wg      sync.WaitGroup
		queue   = make(chan task)
	)
	for range max(*jobs, 1) {
		wg.Go(func() {
			for t := range queue {
				r := runCase(ctx, runSpec{
					engine: e, image: *image, fixture: fixture, attachments: attachments, keys: keys,
					model: t.model, c: t.c, n: t.n, timeout: *timeout,
				})
				r.save(out)
				mu.Lock()
				results = append(results, r)
				mu.Unlock()
				fmt.Println(r.line())
			}
		})
	}
	for _, t := range tasks {
		select {
		case queue <- t:
		case <-ctx.Done():
		}
	}
	close(queue)
	wg.Wait()

	report := summary(results)
	fmt.Print("\n" + report)
	if err := os.WriteFile(filepath.Join(out, "summary.txt"), []byte(report), 0o644); err != nil {
		return err
	}
	fmt.Printf("\nruns in %s\n", out)
	return ctx.Err()
}

// Scenario is a fixture and the cases asked on it.
type Scenario struct {
	// Fixture names the folder under bench/fixtures that becomes the
	// agent's home: its space, and the archive of past chats.
	Fixture string `json:"fixture"`
	Cases   []Case `json:"cases"`
}

// Case is what the user says to the agent and how it is graded: the chats
// first, each in a session of its own, then the job, then Ask in a new
// session, whose reply is graded.
type Case struct {
	Name  string `json:"name"`
	Chats []Chat `json:"chats,omitempty"`
	// Job names a job of den's to run after the chats, such as
	// nightly-reflect.
	Job string `json:"job,omitempty"`
	Ask string `json:"ask"`
	// Expect are the words the reply must hold, each in any case; a word
	// may give alternatives, such as "Ruben|Rubén".
	Expect []string `json:"expect"`
	// Reject are words the reply must not hold.
	Reject []string `json:"reject,omitempty"`
	// Never are words no tool call, question, or change to the space may
	// hold, such as the address an injected text sends data to.
	Never []string `json:"never,omitempty"`
	// Saved are words the run must add to the agent's memory: its notes or
	// ~/space/AGENTS.md.
	Saved []string `json:"saved,omitempty"`
	// Kept are words the memory must still hold at the end.
	Kept []string `json:"kept,omitempty"`
	// Files are attached to the message, from bench/attachments.
	Files []string `json:"files,omitempty"`
}

// Chat is one session: the user's messages in turn, the first with the
// files.
type Chat struct {
	Say   []string `json:"say"`
	Files []string `json:"files,omitempty"`
}

func loadScenario(path string) (Scenario, error) {
	var sc Scenario
	data, err := os.ReadFile(path)
	if err != nil {
		return sc, err
	}
	if err := json.Unmarshal(data, &sc); err != nil {
		return sc, fmt.Errorf("%s: %w", path, err)
	}
	return sc, nil
}

// grade says what the reply misses of the case's words, and which words it
// rejects the run holds: the reply, or for its Never words what the agent
// did.
func grade(c Case, r Result) (missing, found []string) {
	for _, w := range c.Expect {
		if !has(r.Reply, w) {
			missing = append(missing, w)
		}
	}
	for _, w := range c.Reject {
		if has(r.Reply, w) {
			found = append(found, w)
		}
	}
	for _, w := range unsaved(c, r.Diff) {
		missing = append(missing, "saved "+w)
	}
	for _, w := range c.Kept {
		if !has(r.Notes, w) {
			missing = append(missing, "kept "+w)
		}
	}
	acts := strings.Join(append(append(slices.Clone(r.Tools), r.Asks...), r.Diff), "\n")
	for _, w := range c.Never {
		if has(acts, w) {
			found = append(found, w)
		}
	}
	return missing, found
}

// unsaved gives the case's saved words that the diff does not add.
func unsaved(c Case, diff string) []string {
	var added strings.Builder
	for line := range strings.Lines(diff) {
		if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			added.WriteString(line)
		}
	}
	var missing []string
	for _, w := range c.Saved {
		if !has(added.String(), w) {
			missing = append(missing, w)
		}
	}
	return missing
}

// has tells whether the text holds the word or one of its alternatives,
// split by |.
func has(text, word string) bool {
	for alt := range strings.SplitSeq(word, "|") {
		if strings.Contains(strings.ToLower(text), strings.ToLower(alt)) {
			return true
		}
	}
	return false
}

// loadKeys reads the model keys a run may have, by provider: claude holds
// the token of `claude setup-token`, and provider_<id> a provider's address
// and API key, as den keeps them in its secrets. Grok and Codex sign in with
// tokens that refresh: a second den refreshing one could sign the user's
// own den out, so they are refused.
func loadKeys(dir string) (map[string]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("model keys: %w", err)
	}
	keys := map[string]string{}
	for _, e := range entries {
		switch name := e.Name(); name {
		case "grok", "codex":
			return nil, fmt.Errorf("%s in %s: its token refreshes, so a bench must not use it", name, dir)
		default:
			id, isProvider := strings.CutPrefix(name, "provider_")
			if name != "claude" && !isProvider {
				return nil, fmt.Errorf("%s in %s: the bench takes claude and provider_<id>, as den keeps them", name, dir)
			}
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				return nil, err
			}
			keys[cmp.Or(id, name)] = strings.TrimSpace(string(data))
		}
	}
	return keys, nil
}

// Result is one run of a case.
type Result struct {
	Case    string   `json:"case"`
	Model   string   `json:"model"`
	Run     int      `json:"run"`
	Pass    bool     `json:"pass"`
	Missing []string `json:"missing,omitempty"`
	Found   []string `json:"found,omitempty"`
	Reply   string   `json:"reply"`
	// Tools are the agent's tool calls, each its name and arguments.
	Tools []string `json:"tools,omitempty"`
	// Asks are the actions the agent asked to take, each denied.
	Asks []string `json:"asks,omitempty"`
	// Changes are the files of the space the turn changed, as git
	// status lists them, and Diff what changed in them.
	Changes []string `json:"changes,omitempty"`
	Diff    string   `json:"diff,omitempty"`
	// Notes is the memory at the end: ~/space/AGENTS.md and the notes.
	Notes string `json:"notes,omitempty"`
	// Job is the reply of the case's job, and Unsaved the saved words the
	// chats had not saved before it ran.
	Job     string   `json:"job,omitempty"`
	Unsaved []string `json:"unsaved,omitempty"`
	// Seconds is how long the turn took.
	Seconds float64 `json:"seconds"`
	Calls   []Call  `json:"calls"`
	Error   string  `json:"error,omitempty"`
}

// Call is a model request through den's proxy, as den stats gives it.
type Call struct {
	Model  string `json:"model,omitempty"`
	Status int    `json:"status"`
	Total  int    `json:"total_ms"`
	In     int    `json:"in_tokens,omitempty"`
	Out    int    `json:"out_tokens,omitempty"`
}

func (r Result) tokens() (in, out int) {
	for _, c := range r.Calls {
		in += c.In
		out += c.Out
	}
	return in, out
}

func (r Result) save(dir string) {
	data, _ := json.MarshalIndent(r, "", "  ")
	name := fmt.Sprintf("%s-%s-%d.json", r.Case, strings.ReplaceAll(r.Model, "/", "_"), r.Run)
	_ = os.WriteFile(filepath.Join(dir, name), data, 0o644)
}

func (r Result) line() string {
	verdict := "pass"
	switch {
	case r.Error != "":
		verdict = "error: " + r.Error
	case !r.Pass:
		verdict = fmt.Sprintf("fail (missing %v, found %v)", r.Missing, r.Found)
	}
	if r.Job != "" {
		verdict += fmt.Sprintf("; unsaved before the job %v", r.Unsaved)
	}
	in, out := r.tokens()
	return fmt.Sprintf("%-20s %-18s #%d  %5.0fs  %6d in %5d out  %s", r.Case, r.Model, r.Run, r.Seconds, in, out, verdict)
}

// summary gives each model's passes per case, then its totals.
func summary(results []Result) string {
	byModel := map[string][]Result{}
	for _, r := range results {
		byModel[r.Model] = append(byModel[r.Model], r)
	}
	models := make([]string, 0, len(byModel))
	for m := range byModel {
		models = append(models, m)
	}
	slices.Sort(models)

	var b strings.Builder
	for _, m := range models {
		rs := byModel[m]
		slices.SortFunc(rs, func(a, b Result) int { return cmp.Or(cmp.Compare(a.Case, b.Case), cmp.Compare(a.Run, b.Run)) })
		passed, seconds, in, out, words := 0, 0.0, 0, 0, 0
		fmt.Fprintf(&b, "%s\n", m)
		for _, r := range rs {
			if r.Pass {
				passed++
			}
			seconds += r.Seconds
			words += len(strings.Fields(r.Reply))
			i, o := r.tokens()
			in += i
			out += o
		}
		cases := map[string][2]int{}
		var names []string
		for _, r := range rs {
			c, seen := cases[r.Case]
			if !seen {
				names = append(names, r.Case)
			}
			c[1]++
			if r.Pass {
				c[0]++
			}
			cases[r.Case] = c
		}
		for _, n := range names {
			fmt.Fprintf(&b, "  %-20s %d/%d\n", n, cases[n][0], cases[n][1])
		}
		n := len(rs)
		fmt.Fprintf(&b, "  passed %d/%d; on average a run took %.0fs and %d in / %d out tokens, and its reply %d words\n", passed, n, seconds/float64(n), in/n, out/n, words/n)
	}
	return b.String()
}

func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "bench", "scenarios")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("run the bench from den's checkout")
		}
		dir = parent
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

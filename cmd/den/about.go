package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/unsady/den/internal/chat"
	"github.com/unsady/den/internal/client"
	"github.com/unsady/den/internal/config"
)

// aboutCommand tells the agent where it runs and on which models.
func aboutCommand(cfg config.Config, args []string) error {
	if len(args) > 0 {
		return errors.New("about takes no arguments")
	}

	var a chat.About
	path := "/about?session=" + url.QueryEscape(os.Getenv("DEN_SESSION"))
	if err := client.New(cfg).Do(http.MethodGet, path, nil, &a); err != nil {
		return err
	}

	home, _ := os.UserHomeDir()
	fmt.Print(aboutText(a, version, home, cfg.Space))
	return nil
}

func aboutText(a chat.About, version, home, space string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "den %s. You run in den's container: your home is %s, your space and memory are in %s.\n", version, home, space)
	if a.Model != nil {
		fmt.Fprintf(&b, "This %s session runs on %s.\n", a.Kind, modelLine(*a.Model))
	}
	fmt.Fprintf(&b, "Main model: %s.\n", modelLine(a.Main))
	if a.Second != nil {
		fmt.Fprintf(&b, "Second model, for jobs with --slot second: %s.\n", modelLine(*a.Second))
	} else {
		b.WriteString("No second model: jobs with --slot second run on the main one.\n")
	}
	fmt.Fprintf(&b, "Providers: %s. `den models <words>` lists their models.\n", strings.Join(a.Providers, ", "))
	if len(a.Decision) > 0 {
		fmt.Fprintf(&b, "Decision models, for den map --questions: %s.\n", strings.Join(a.Decision, ", "))
	}
	return b.String()
}

// modelsCommand lists the models den can run, the ones whose name has all
// the given words when there are any.
func modelsCommand(cfg config.Config, args []string) error {
	var list []chat.Model
	if err := client.New(cfg).Do(http.MethodGet, "/models", nil, &list); err != nil {
		return err
	}
	fmt.Print(modelsText(list, args))
	return nil
}

// shownModels is how many models a list shows before it asks for words.
const shownModels = 40

func modelsText(list []chat.Model, words []string) string {
	var found []chat.Model
	for _, m := range list {
		text := strings.ToLower(m.Provider + "/" + m.Model + " " + m.Name)
		if !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(text, strings.ToLower(w)) }) {
			found = append(found, m)
		}
	}

	var b strings.Builder
	if len(list) == 0 {
		return "fx listed no models; den's log says why.\n"
	}
	if len(found) == 0 {
		b.WriteString("No model matches.\n")
	}

	// Without words, a long list shows only how many each provider has.
	if len(words) == 0 && len(found) > shownModels {
		var providers []string
		count := map[string]int{}
		for _, m := range found {
			if count[m.Provider] == 0 {
				providers = append(providers, m.Provider)
			}
			count[m.Provider]++
		}
		for _, p := range providers {
			fmt.Fprintf(&b, "%s: %d models\n", p, count[p])
		}
		b.WriteString("`den models <words>` lists the ones whose name has all the words, such as `den models openrouter free`.\n")
		return b.String()
	}

	for i, m := range found {
		if i == shownModels {
			fmt.Fprintf(&b, "…and %d more; add words to narrow it down.\n", len(found)-shownModels)
			break
		}
		b.WriteString(modelLine(m) + "\n")
	}
	return b.String()
}

// modelLine names a model as den map --model takes it, with its name and
// context window when known.
func modelLine(m chat.Model) string {
	line := m.Provider + "/" + m.Model
	if m.Model == "" {
		line = m.Provider + "'s default model"
	}
	var about []string
	if m.Name != "" && m.Name != m.Model {
		about = append(about, m.Name)
	}
	if m.Effort != "" {
		about = append(about, "effort "+m.Effort)
	}
	if m.Window > 0 {
		about = append(about, fmt.Sprintf("%dk context", m.Window/1000))
	}
	if len(about) > 0 {
		line += " (" + strings.Join(about, ", ") + ")"
	}
	return line
}

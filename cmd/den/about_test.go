package main

import (
	"strings"
	"testing"

	"github.com/unsady/den/internal/chat"
)

func TestAboutText(t *testing.T) {
	main := chat.Model{Provider: "claude", Model: "opus", Name: "Claude Opus", Effort: "medium", Window: 200000}
	session := chat.Model{Provider: "opencode-go", Model: "glm-5.3", Name: "glm-5.3"}
	a := chat.About{Kind: "job", Model: &session, Main: main, Providers: []string{"claude", "opencode-go"}}

	got := aboutText(a, "v1.0.0", "/home/agent", "/home/agent/space")
	for _, want := range []string{
		"den v1.0.0. You run in den's container: your home is /home/agent",
		"This job session runs on opencode-go/glm-5.3.\n",
		"Main model: claude/opus (Claude Opus, effort medium, 200k context).\n",
		"No second model",
		"Providers: claude, opencode-go.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "Decision") {
		t.Errorf("decision models without any:\n%s", got)
	}

	a.Decision = []string{"typesafe/jev-latest"}
	if got := aboutText(a, "v1.0.0", "/home/agent", "/home/agent/space"); !strings.Contains(got, "Decision models, for den map --questions: typesafe/jev-latest.\n") {
		t.Errorf("no decision models in\n%s", got)
	}
}

func TestModelsText(t *testing.T) {
	var list []chat.Model
	for i := range 45 {
		list = append(list, chat.Model{Provider: "openrouter", Model: "model-" + string(rune('a'+i%26)) + string(rune('a'+i/26))})
	}
	list = append(list, chat.Model{Provider: "opencode-go", Model: "hy4-flash-free", Name: "Hy4 Flash"})

	// A long list without words shows how many each provider has.
	got := modelsText(list, nil)
	if !strings.Contains(got, "openrouter: 45 models\nopencode-go: 1 models\n") {
		t.Errorf("counts:\n%s", got)
	}

	// Words keep the models that have them all, in any case.
	if got := modelsText(list, []string{"FLASH", "free"}); got != "opencode-go/hy4-flash-free (Hy4 Flash)\n" {
		t.Errorf("search: %q", got)
	}
	if got := modelsText(list, []string{"openrouter"}); !strings.Contains(got, "…and 5 more") {
		t.Errorf("cut:\n%s", got)
	}
	if got := modelsText(list, []string{"nothing"}); got != "No model matches.\n" {
		t.Errorf("none: %q", got)
	}
}

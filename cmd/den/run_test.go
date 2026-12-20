package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// Several arguments reach the command as they were, through bash.
func TestShellJoin(t *testing.T) {
	args := []string{"printf", `%s\n`, "New York", "a|b", "it's", "", "$HOME"}
	if got := shellJoin(args[:3]); got != `printf '%s\n' 'New York'` {
		t.Errorf("shellJoin = %s", got)
	}
	out, err := exec.Command("bash", "-c", shellJoin(args)).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n"); !slices.Equal(got, args[2:]) {
		t.Errorf("bash got %q, want %q", got, args[2:])
	}
}

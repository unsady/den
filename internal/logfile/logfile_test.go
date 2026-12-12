package logfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotates(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(state, Dir, Name)
	w, err := open(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"one\n", "two\n", "three\n", "four\n", "fives\n"} {
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}

	var got []string
	for _, p := range Paths(state) {
		data, _ := os.ReadFile(p)
		got = append(got, string(data))
	}
	// Each file takes lines up to 10 bytes; the oldest are dropped.
	if want := []string{"three\n", "four\n", "fives\n"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("files = %q, want %q", got, want)
	}
}

func TestReopenKeepsSize(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(state, Dir, Name)
	w, _ := open(path, 10)
	w.Write([]byte("12345678\n"))
	w.f.Close()

	// A restarted den goes on from the file's size.
	w, _ = open(path, 10)
	w.Write([]byte("next\n"))
	if data, _ := os.ReadFile(path + ".1"); string(data) != "12345678\n" {
		t.Errorf("older file = %q", data)
	}
}

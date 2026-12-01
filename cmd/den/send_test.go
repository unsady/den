package main

import (
	"strings"
	"testing"
)

func TestSentRemindsOfWidget(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 16))

	if got := sent(png, false, false, "a.png"); !strings.Contains(got, "--widget") {
		t.Errorf("a picture without data: %q", got)
	}
	if got := sent(png, true, false, "a.png"); got != "sent" {
		t.Errorf("a picture with data: %q", got)
	}
	if got := sent([]byte("%PDF-1.7"), false, false, "a.pdf"); got != "sent" {
		t.Errorf("a document: %q", got)
	}

	// A picture that replaced another keeps the reminder.
	if got := sent(png, false, true, "a.png"); !strings.Contains(got, "replaced the a.png") || !strings.Contains(got, "--widget") {
		t.Errorf("a replaced picture: %q", got)
	}
}

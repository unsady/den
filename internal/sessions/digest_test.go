package sessions

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// session writes a root session whose user wrote messages at the given
// minutes after base, each with a reply.
func session(t *testing.T, dir, id string, base int64, minutes ...int) string {
	t.Helper()

	var log strings.Builder
	last := base
	for _, m := range minutes {
		at := base + int64(m)*60_000
		fmt.Fprintf(&log, `{"kind":"item","type":"user","ts":%d,"data":{"text":"%s asks at %d"}}`+"\n", at, id, m)
		fmt.Fprintf(&log, `{"kind":"item","type":"assistant","ts":%d,"data":{"text":"%s answers at %d"}}`+"\n", at+1000, id, m)
		last = at + 1000
	}
	write(t, filepath.Join(dir, id, "log.jsonl"), log.String())
	return fmt.Sprintf(`{"op":"put","id":"%s","role":"root","title":"%s","created":%d,"updated":%d}`+"\n", id, id, base, last)
}

func TestCollect(t *testing.T) {
	dir := t.TempDir()
	base := int64(1794165718796)
	index := session(t, dir, "old", base, 0) +
		session(t, dir, "long", base, 1, 30, 60) +
		session(t, dir, "job", base, 40) +
		session(t, dir, "answered", base, 41, 42) +
		session(t, dir, "self", base, 43) +
		session(t, dir, "late", base, 50)
	write(t, filepath.Join(dir, "index.jsonl"), index)
	jobs := map[string]bool{"job": true, "answered": true}
	cutoff := time.UnixMilli(base + 20*60_000)

	d, err := Collect(dir, cutoff, "self", jobs, Budget)
	if err != nil {
		t.Fatal(err)
	}
	if d.Count != 3 || d.Rest != 0 {
		t.Fatalf("want answered, late and long, got %d and %d more:\n%s", d.Count, d.Rest, d.Text)
	}
	for _, want := range []string{"answered asks at 42", "late asks at 50", "long asks at 1", "long asks at 30", "(earlier turns left out)"} {
		if !strings.Contains(d.Text, want) {
			t.Errorf("missing %q in:\n%s", want, d.Text)
		}
	}
	for _, unwanted := range []string{"old asks", "job asks", "self asks"} {
		if strings.Contains(d.Text, unwanted) {
			t.Errorf("%q should be left out:\n%s", unwanted, d.Text)
		}
	}
	if strings.Index(d.Text, "# answered") > strings.Index(d.Text, "# long") {
		t.Error("sessions should come oldest first")
	}
	if want := time.UnixMilli(base + 60*60_000 + 1000); !d.End.Equal(want) {
		t.Errorf("end %v, want %v", d.End, want)
	}

	// A small budget takes the first session whatever its size, and ends
	// the review there.
	d, _ = Collect(dir, cutoff, "self", jobs, 10)
	if d.Count != 1 || d.Rest != 2 || !strings.Contains(d.Text, "# answered") {
		t.Fatalf("small budget: %d and %d more:\n%s", d.Count, d.Rest, d.Text)
	}
	if want := time.UnixMilli(base + 42*60_000 + 1000); !d.End.Equal(want) {
		t.Errorf("small budget ends at %v, want %v", d.End, want)
	}

	// The next review starts there and takes the rest.
	d, _ = Collect(dir, d.End, "self", jobs, 10)
	if d.Count != 1 || d.Rest != 1 || !strings.Contains(d.Text, "# late") {
		t.Fatalf("second part: %d and %d more:\n%s", d.Count, d.Rest, d.Text)
	}
}

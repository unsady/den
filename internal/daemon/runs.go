package daemon

import (
	"context"
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/unsady/den/internal/api"
	"github.com/unsady/den/internal/events"
	"github.com/unsady/den/internal/notify"
)

// What den shows while den map and den run go on in its background: in the
// app, a line in the session that started the runs; in Telegram, one
// message with a line for each run whose session's replies go there, which
// den deletes once none is left.

// runsEvery is how often den edits the message, so Telegram does not
// refuse the edits as too many.
var runsEvery = 10 * time.Second

// backgroundRun is one den map or den run in den's background; a den map
// run is as far as its last progress report says.
type backgroundRun struct {
	id string
	// kind is the command, den map or den run.
	kind string
	// session is the session whose agent started the run.
	session string
	label   string
	started time.Time
	done    int
	total   int
	failed  int
	cancel  context.CancelFunc
	// stopped says who stopped the run, such as "by the user", for its
	// session to hear; "" for no one.
	stopped string
}

// runStarted adds a run to the message, and starts showing the message
// when it is the first.
func (d *daemon) runStarted(id string, r *backgroundRun) {
	r.id, r.started = id, time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.runs[id] = r
	d.runsChanged = true
	if !d.runsShown {
		d.runsShown = true
		d.wg.Add(1)
		go d.showRuns()
	}
	d.wakeRuns()
}

// runProgress keeps how far a run is. It returns false for a run den does
// not know.
func (d *daemon) runProgress(run string, done, total, failed int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	r, ok := d.runs[run]
	if ok {
		r.done, r.total, r.failed = done, total, failed
		d.runsChanged = true
	}
	return ok
}

// runEnded takes a run off the message, before den tells the agent what
// came of it.
func (d *daemon) runEnded(run string) {
	d.mu.Lock()
	delete(d.runs, run)
	d.runsChanged = true
	d.mu.Unlock()
	d.wakeRuns()
}

// stopRun stops the run id. who is what its session hears after "was
// stopped", such as "by the user".
func (d *daemon) stopRun(id, who string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	run, ok := d.runs[id]
	if !ok {
		return api.Errorf(http.StatusNotFound, "no run %s goes on", id)
	}
	if run.stopped == "" {
		run.stopped = who
	}
	run.cancel()
	return nil
}

// wakeRuns has showRuns show the runs now. Only progress waits for the
// next edit: a run's start and end are rare.
func (d *daemon) wakeRuns() {
	select {
	case d.runsWake <- struct{}{}:
	default:
	}
}

// showRuns keeps the app's lines and the Telegram message up to date while
// runs go on, and clears them when none is left.
func (d *daemon) showRuns() {
	defer d.wg.Done()
	t := time.NewTicker(runsEvery)
	defer t.Stop()

	var id int64
	shown := map[string][]events.Progress{}
	for {
		d.mu.Lock()
		// Copies, since the runs' progress changes under d.mu.
		runs := map[string]*backgroundRun{}
		for k, r := range d.runs {
			c := *r
			runs[k] = &c
		}
		changed, left := d.runsChanged, len(d.runs)
		d.runsChanged = false
		// A run that starts after this shows in a message of its own.
		d.runsShown = left > 0
		d.mu.Unlock()

		if changed || left == 0 {
			now := sessionRuns(runs)
			for session := range shown {
				if _, ok := now[session]; !ok {
					d.events.Publish(events.Event{Type: events.Run, Session: session})
				}
			}
			for session, list := range now {
				if !slices.Equal(shown[session], list) {
					d.events.Publish(events.Event{Type: events.Run, Session: session, Runs: list})
				}
			}
			shown = now
			id = d.showRunsIn(id, runs)
		}
		if left == 0 {
			return
		}

		select {
		case <-d.ctx.Done():
			// den stops the runs as it stops, and nothing would take the
			// message away after.
			d.showRunsIn(id, nil)
			d.mu.Lock()
			d.runsShown = false
			d.mu.Unlock()
			return
		case <-t.C:
		case <-d.runsWake:
		}
	}
}

// telegramRuns keeps the runs whose sessions' replies go to Telegram.
func (d *daemon) telegramRuns(runs map[string]*backgroundRun) map[string]*backgroundRun {
	maps.DeleteFunc(runs, func(_ string, r *backgroundRun) bool { return !d.chat.ToTelegram(r.session) })
	return runs
}

// showRunsIn puts the runs whose replies go to Telegram in its message id,
// posting it when there is none and deleting it when no run is left. It
// returns the message's id, 0 once there is none.
func (d *daemon) showRunsIn(id int64, runs map[string]*backgroundRun) int64 {
	telegram, err := notify.Load(d.cfg)
	if err != nil {
		return id
	}
	runs = d.telegramRuns(runs)

	// A den that stops still takes the message away.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(d.ctx), 20*time.Second)
	defer cancel()
	switch {
	case len(runs) == 0 && id != 0:
		err = telegram.Delete(ctx, id)
		id = 0
	case len(runs) == 0:
	case id == 0:
		id, err = telegram.Post(ctx, runsText(runs))
	default:
		err = telegram.Edit(ctx, id, runsText(runs))
	}
	if err != nil {
		log.Printf("background runs: %v", err)
	}
	return id
}

// sessionRuns gives each session that started runs what the app shows of
// them, the oldest first.
func sessionRuns(runs map[string]*backgroundRun) map[string][]events.Progress {
	bySession := map[string][]events.Progress{}
	for _, r := range sorted(runs) {
		if r.session == "" {
			continue
		}
		bySession[r.session] = append(bySession[r.session], events.Progress{
			ID: r.id, Kind: r.kind, Label: r.label, Started: r.started, Done: r.done, Failed: r.failed, Total: r.total,
		})
	}
	return bySession
}

// runsText lists the runs, the oldest first.
func runsText(runs map[string]*backgroundRun) string {
	var lines []string
	for _, r := range sorted(runs) {
		lines = append(lines, "🗂 "+r.kind+" · "+r.line())
	}
	return strings.Join(lines, "\n")
}

// sorted lists the runs, the oldest first.
func sorted(runs map[string]*backgroundRun) []*backgroundRun {
	list := slices.Collect(maps.Values(runs))
	slices.SortFunc(list, func(a, b *backgroundRun) int { return a.started.Compare(b.started) })
	return list
}

// line says how far r is: "Sort the job ads · 38 of 54 · 1 failed", or
// for a den run "Download the archive · since 14:05".
func (r *backgroundRun) line() string {
	if r.kind == runKind {
		return r.label + " · since " + r.started.Format("15:04")
	}
	line := fmt.Sprintf("%s · %d of %d", r.label, r.done, r.total)
	if r.failed > 0 {
		line += fmt.Sprintf(" · %d failed", r.failed)
	}
	return line
}

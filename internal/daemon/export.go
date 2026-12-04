package daemon

import (
	"log"
	"os"
	"strings"
	"time"

	"github.com/unsady/den/internal/events"
	"github.com/unsady/den/internal/proc"
)

// exportDelay gathers the turns that end close together into one export.
const exportDelay = 5 * time.Second

// exports keeps the markdown archive of the conversations, which the agent
// searches, in step with fx: it exports after a turn ends or a session is
// deleted, and once at start for what changed while den was down.
func (d *daemon) exports() {
	due := make(chan struct{}, 1)
	signal := func() {
		select {
		case due <- struct{}{}:
		default:
		}
	}
	go func() {
		for {
			l, stop := d.events.Listen()
			for e := range l {
				if e.Type == events.Idle || e.Type == events.Deleted {
					signal()
				}
			}
			stop()
			if d.ctx.Err() != nil {
				return
			}
			// The hub dropped us, so a turn may have ended unheard.
			signal()
		}
	}()

	d.export()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-due:
		}
		select {
		case <-d.ctx.Done():
			return
		case <-time.After(exportDelay):
		}
		d.export()
	}
}

// export runs `den sessions export` as the agent: the archive is in the
// agent's home, where den, running as root, must not write.
func (d *daemon) export() {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("export: %v", err)
		return
	}

	cmd, err := proc.Command(d.ctx, d.cfg, exe, "sessions", "export")
	if err != nil {
		log.Printf("export: %v", err)
		return
	}

	out, err := cmd.CombinedOutput()
	if err != nil {
		log.Printf("export: %v: %s", err, strings.TrimSpace(string(out)))
	}
}

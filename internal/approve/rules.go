package approve

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/unsady/den/internal/atomicfile"
)

const (
	// rulesFile keeps the kinds of action the user allowed for good.
	rulesFile = "approvals.json"
	// logFile keeps the actions that changed something outside, one JSON
	// per line.
	logFile = "actions.jsonl"
	// keptActions is how many actions the log keeps.
	keptActions = 500
)

// Rule is a kind of action the user allowed for good, or for an hour when
// Until is set.
type Rule struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	// Source names where the action goes in a word, as its question did,
	// such as "Gmail", for the apps to group the rules by.
	Source string    `json:"source,omitempty"`
	Added  time.Time `json:"added"`
	// Until is when a rule allowed for an hour ends; den does not keep
	// such rules on disk.
	Until time.Time `json:"-"`
}

// ID names the rule briefly, for a button.
func (r Rule) ID() string {
	key := r.Key
	// An hour's scope can be the key of a rule for good, as mail to one
	// address is: its own ID keeps them apart.
	if !r.Until.IsZero() {
		key = "hour " + key
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:12]
}

// Action is one entry of the log.
type Action struct {
	At      time.Time `json:"at"`
	What    string    `json:"what"`
	Outcome string    `json:"outcome"`
}

// Rules returns the kinds of action the user allowed for good, oldest
// first.
func (a *Asker) Rules() []Rule {
	a.mu.Lock()
	defer a.mu.Unlock()
	rules, err := a.loadRules()
	if err != nil {
		log.Printf("approve: %v", err)
	}
	return rules
}

// Hours returns the scopes the user allowed for an hour that have not
// ended, the one that ends first first.
func (a *Asker) Hours() []Rule {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	var list []Rule
	for scope, r := range a.hours {
		if !now.Before(r.Until) {
			delete(a.hours, scope)
			continue
		}
		list = append(list, r)
	}
	slices.SortFunc(list, func(a, b Rule) int { return a.Until.Compare(b.Until) })
	return list
}

// Forget removes the rule with id, for good or for an hour, and returns it,
// or false when there is none.
func (a *Asker) Forget(id string) (Rule, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	for scope, r := range a.hours {
		if r.ID() == id {
			delete(a.hours, scope)
			return r, true
		}
	}

	rules, err := a.loadRules()
	if err != nil {
		log.Printf("approve: %v", err)
		return Rule{}, false
	}
	for i, r := range rules {
		if r.ID() == id {
			if err := a.saveRules(append(rules[:i:i], rules[i+1:]...)); err != nil {
				log.Printf("approve: %v", err)
				return Rule{}, false
			}
			return r, true
		}
	}
	return Rule{}, false
}

// allowed says whether the user allowed key for good. Rules it cannot read
// allow nothing: the action asks.
func (a *Asker) allowed(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	rules, err := a.loadRules()
	if err != nil {
		log.Printf("approve: %v", err)
	}
	for _, r := range rules {
		if r.Key == key {
			return true
		}
	}
	return false
}

func (a *Asker) allow(key, label, source string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	rules, err := a.loadRules()
	if err != nil {
		// Saving over rules it cannot read would lose them.
		return err
	}
	for _, r := range rules {
		if r.Key == key {
			return nil
		}
	}
	return a.saveRules(append(rules, Rule{Key: key, Label: label, Source: source, Added: time.Now()}))
}

// loadRules reads the rules. The caller holds a.mu.
func (a *Asker) loadRules() ([]Rule, error) {
	var rules []Rule
	path := filepath.Join(a.cfg.State, rulesFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &rules)
	}
	if err != nil {
		return nil, fmt.Errorf("reading the rules in %s: %w", path, err)
	}
	// Rules from before den kept the source have none; den map's own are
	// known by their key.
	for i, r := range rules {
		if r.Source == "" && strings.HasPrefix(r.Key, "map ") {
			rules[i].Source = "den map"
		}
	}
	return rules, nil
}

// saveRules writes the rules. The caller holds a.mu.
func (a *Asker) saveRules(rules []Rule) error {
	data, err := json.MarshalIndent(rules, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(a.cfg.State, rulesFile)
	return atomicfile.Write(path, append(data, '\n'), 0o600)
}

// Note adds an action to the log, such as a request that wrote somewhere
// without a question.
func (a *Asker) Note(what, outcome string) {
	if a.cfg.State == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	line, _ := json.Marshal(Action{At: time.Now(), What: what, Outcome: outcome})
	path := filepath.Join(a.cfg.State, logFile)
	actions := a.readLog()
	if len(actions) >= 2*keptActions {
		// Rewrite the log with its newest actions once it holds twice as many.
		var buf bytes.Buffer
		for _, act := range actions[len(actions)-keptActions:] {
			kept, _ := json.Marshal(act)
			buf.Write(append(kept, '\n'))
		}
		buf.Write(append(line, '\n'))
		atomicfile.Write(path, buf.Bytes(), 0o600)
		return
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("approve: %v", err)
		return
	}
	defer f.Close()
	f.Write(append(line, '\n'))
}

// Actions returns the logged actions since a time, oldest first.
func (a *Asker) Actions(since time.Time) []Action {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []Action
	for _, act := range a.readLog() {
		if !act.At.Before(since) {
			out = append(out, act)
		}
	}
	return out
}

// readLog reads the whole log. The caller holds a.mu.
func (a *Asker) readLog() []Action {
	f, err := os.Open(filepath.Join(a.cfg.State, logFile))
	if err != nil {
		return nil
	}
	defer f.Close()

	var actions []Action
	scan := bufio.NewScanner(f)
	scan.Buffer(nil, 1<<20)
	for scan.Scan() {
		var act Action
		if json.Unmarshal(scan.Bytes(), &act) == nil {
			actions = append(actions, act)
		}
	}
	return actions
}

package models

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/unsady/den/internal/config"
)

// TypeSafe names TypeSafe's System One API, whose Jev model answers typed
// questions about a text. den map asks it; fx does not, so den keeps its
// key without a provider in fx's settings, and the proxy serves it like
// any provider's.
const TypeSafe = "typesafe"

// decision are the providers of decision models, which answer typed
// questions with probabilities instead of chatting, each with its default
// model. Only den map asks them, with --questions.
var decision = map[string]string{TypeSafe: "jev-latest"}

// Decides says whether provider serves decision models, and its default.
func Decides(provider string) (model string, ok bool) {
	model, ok = decision[provider]
	return model, ok
}

// Decision lists the decision models of the providers the user connected,
// as provider/model.
func Decision(cfg config.Config) []string {
	var list []string
	for _, name := range slices.Sorted(maps.Keys(decision)) {
		if _, err := os.Stat(filepath.Join(cfg.Secrets, "provider_"+name)); err == nil {
			list = append(list, name+"/"+decision[name])
		}
	}
	return list
}

// typesafeAPI is the API's address; tests change it.
var typesafeAPI = "https://api.typesafe.ai/v1"

// ConnectTypeSafe checks key with the API and keeps it in den's secrets.
func (m *Models) ConnectTypeSafe(ctx context.Context, key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("the key is empty")
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, typesafeAPI+"/models", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := (&http.Client{Transport: m.transport}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("TypeSafe refused the key: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	secret, _ := json.Marshal(provider{BaseURL: typesafeAPI, Key: key})
	return writeSecret(filepath.Join(m.cfg.Secrets, "provider_"+TypeSafe), secret)
}

// DisconnectTypeSafe forgets the key.
func (m *Models) DisconnectTypeSafe() error {
	err := os.Remove(filepath.Join(m.cfg.Secrets, "provider_"+TypeSafe))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

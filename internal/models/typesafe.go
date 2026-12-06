package models

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// TypeSafe names TypeSafe's System One API, whose Jev model answers typed
// questions about a text. den map asks it; fx does not, so den keeps its
// key without a provider in fx's settings, and the proxy serves it like
// any provider's.
const TypeSafe = "typesafe"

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

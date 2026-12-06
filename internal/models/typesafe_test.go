package models

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/unsady/den/internal/config"
)

func TestConnectTypeSafe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer good" {
			http.Error(w, "bad key", http.StatusUnauthorized)
		}
	}))
	defer srv.Close()
	original := typesafeAPI
	typesafeAPI = srv.URL
	t.Cleanup(func() { typesafeAPI = original })

	root := t.TempDir()
	m := New(config.Config{State: filepath.Join(root, "state"), Secrets: filepath.Join(root, "secrets"), Sessions: filepath.Join(root, "agent", ".fx", "sessions", "v2")})
	secret := filepath.Join(root, "secrets", "provider_typesafe")

	if err := m.ConnectTypeSafe(context.Background(), "bad"); err == nil {
		t.Fatal("a refused key was kept")
	}
	if _, err := os.Stat(secret); err == nil {
		t.Fatal("a refused key was saved")
	}

	if err := m.ConnectTypeSafe(context.Background(), " good\n"); err != nil {
		t.Fatal(err)
	}
	p, err := m.load(TypeSafe)
	if err != nil || p.Key != "good" || p.BaseURL != srv.URL {
		t.Fatalf("%+v, %v", p, err)
	}
	data, _ := os.ReadFile(secret)
	if !json.Valid(data) {
		t.Errorf("secret %s", data)
	}

	if err := m.DisconnectTypeSafe(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.load(TypeSafe); err == nil {
		t.Error("the key stayed")
	}
}

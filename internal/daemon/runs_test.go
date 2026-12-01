package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/store"
)

// The CLI asks den's socket which sessions are job runs, so the nightly
// review leaves them out.
func TestJobRunsRoute(t *testing.T) {
	cfg := config.Config{State: t.TempDir()}
	db, err := store.Open(filepath.Join(cfg.State, store.File))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	for _, s := range []store.Session{
		{ID: "run", Kind: store.KindJob, Job: "news"},
		{ID: "tidy", Kind: store.KindJob, Job: tidyJob},
		{ID: "chat", Kind: store.KindChat},
	} {
		if err := db.AddSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.SetArchived(ctx, "run", true); err != nil {
		t.Fatal(err)
	}

	d := &daemon{ctx: ctx, cfg: cfg, db: db}
	for path, want := range map[string][]string{
		"/sessions/runs":     {"run", "tidy"},
		"/sessions/runs?own": {"tidy"},
	} {
		rec := httptest.NewRecorder()
		d.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", path, rec.Code, rec.Body)
		}

		var ids []string
		if err := json.Unmarshal(rec.Body.Bytes(), &ids); err != nil {
			t.Fatal(err)
		}
		slices.Sort(ids)
		if !slices.Equal(ids, want) {
			t.Errorf("%s: want %v, got %v", path, want, ids)
		}
	}
}

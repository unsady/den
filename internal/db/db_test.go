package db

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/unsady/den/internal/config"
)

func TestNew(t *testing.T) {
	for _, tc := range []struct {
		name, ssh string
		ok        bool
	}{
		{"shop", "", true},
		{"shop", "deploy@db.example.com", true},
		{"shop", "deploy@10.0.0.5:2222", true},
		{"Shop", "", false},
		{"shop", "db.example.com", false},
		{"shop", "deploy@host -oProxyCommand=x", false},
	} {
		_, err := New(tc.name, tc.ssh, "")
		if (err == nil) != tc.ok {
			t.Errorf("New(%q, %q) = %v", tc.name, tc.ssh, err)
		}
	}
}

// testDB adds a database whose connection string is in env, or skips.
func testDB(t *testing.T, env string) config.Config {
	t.Helper()
	dsn := os.Getenv(env)
	if dsn == "" {
		t.Skipf("%s is not set", env)
	}
	dir := t.TempDir()
	cfg := config.Config{State: dir, Secrets: filepath.Join(dir, "secrets")}
	d, err := New("shop", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.Secrets, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Secrets, d.SecretFile()), []byte(dsn+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Save(cfg, []Database{d}); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// A role that can write still cannot through den: the transaction is
// read-only, and the agent's statement cannot change that.
func TestQueryReadOnly(t *testing.T) {
	cfg := testDB(t, "DEN_TEST_POSTGRES_WRITER")
	ctx := context.Background()

	r, err := Query(ctx, cfg, "shop", "", "SELECT name, email, note FROM customers ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 2 || *r.Rows[0][0] != "Sam Rivera" || r.Rows[1][1] != nil {
		t.Errorf("rows = %v", r.Rows)
	}

	for _, sql := range []string{
		"DELETE FROM customers",
		"CREATE TABLE x (id int)",
		"SET TRANSACTION READ WRITE",
		"SELECT 1; DELETE FROM customers",
	} {
		if _, err := Query(ctx, cfg, "shop", "", sql); err == nil {
			t.Errorf("%s: no error", sql)
		}
	}
	// COMMIT ends den's transaction, and nothing runs after it.
	_, _ = Query(ctx, cfg, "shop", "", "COMMIT")
	r, err = Query(ctx, cfg, "shop", "", "SELECT count(*) FROM customers")
	if err != nil {
		t.Fatal(err)
	}
	if *r.Rows[0][0] != "2" {
		t.Errorf("a write went through: %s customers left", *r.Rows[0][0])
	}
	if _, err := Query(ctx, cfg, "shop", "", "DELETE FROM customers"); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("DELETE: %v", err)
	}
}

func TestQueryLimits(t *testing.T) {
	cfg := testDB(t, "DEN_TEST_POSTGRES")
	r, err := Query(context.Background(), cfg, "shop", "", "SELECT g FROM generate_series(1, 2000) g")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != MaxRows || !r.More {
		t.Errorf("%d rows, more %v", len(r.Rows), r.More)
	}

	// One value past the limit is cut.
	r, err = Query(context.Background(), cfg, "shop", "", "SELECT repeat('x', 3000000)")
	if err != nil {
		t.Fatal(err)
	}
	if len(*r.Rows[0][0]) != MaxText || !r.More {
		t.Errorf("%d bytes, more %v", len(*r.Rows[0][0]), r.More)
	}
}

func TestSchema(t *testing.T) {
	cfg := testDB(t, "DEN_TEST_POSTGRES")
	ctx := context.Background()

	r, err := Schema(ctx, cfg, "shop", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for _, row := range r.Rows {
		tables = append(tables, *row[0])
	}
	// The reader may read only the view.
	if strings.Join(tables, ",") != "public.customers_public" {
		t.Errorf("tables = %v", tables)
	}

	// A database with no tables names the others.
	r, err = Schema(ctx, cfg, "shop", "template1", "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.Databases, "postgres") {
		t.Errorf("databases = %v", r.Databases)
	}

	r, err = Schema(ctx, cfg, "shop", "", "customers_public")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 1 || *r.Rows[0][1] != "id integer, name text, created date" {
		t.Errorf("columns = %v", r.Rows)
	}
}

func TestQueryUnknown(t *testing.T) {
	dir := t.TempDir()
	_, err := Query(context.Background(), config.Config{State: dir, Secrets: dir}, "shop", "", "SELECT 1")
	if err == nil || !strings.Contains(err.Error(), "no such database") {
		t.Errorf("err = %v", err)
	}
}

// Through SSH, den keeps the server's key the first time and refuses
// another after that.
func TestSSH(t *testing.T) {
	via, key := os.Getenv("DEN_TEST_SSH"), os.Getenv("DEN_TEST_SSH_KEY")
	if via == "" || key == "" {
		t.Skip("DEN_TEST_SSH and DEN_TEST_SSH_KEY are not set")
	}
	cfg := testDB(t, "DEN_TEST_SSH_POSTGRES")
	data, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Secrets, KeyFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := Find(cfg, "shop")
	if err != nil {
		t.Fatal(err)
	}
	d.SSH = via
	if err := Save(cfg, []Database{d}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if _, err := Query(ctx, cfg, "shop", "", "SELECT 1"); err == nil || !strings.Contains(err.Error(), "den db check") {
		t.Fatalf("before the check: %v", err)
	}
	if err := Check(ctx, cfg, &d); err != nil {
		t.Fatal(err)
	}
	if d.HostKey == "" {
		t.Fatal("no host key kept")
	}
	if err := Save(cfg, []Database{d}); err != nil {
		t.Fatal(err)
	}
	r, err := Query(ctx, cfg, "shop", "", "SELECT name FROM customers_public ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 2 {
		t.Errorf("rows = %v", r.Rows)
	}

	d.HostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
	if err := Save(cfg, []Database{d}); err != nil {
		t.Fatal(err)
	}
	if _, err := Query(ctx, cfg, "shop", "", "SELECT 1"); err == nil || !strings.Contains(err.Error(), "den db check") {
		t.Errorf("another server key, to the agent: %v", err)
	}
	if err := Check(ctx, cfg, &d); err == nil || !strings.Contains(err.Error(), "key changed") {
		t.Errorf("another server key, to the user: %v", err)
	}
}

func TestAuthorizedLine(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{State: dir, Secrets: filepath.Join(dir, "secrets")}
	d, _ := New("shop", "deploy@db.example.com", "")
	if err := os.MkdirAll(cfg.Secrets, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Secrets, d.SecretFile()), []byte("postgres://reader:pw@localhost/shop\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	line, err := AuthorizedLine(cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, `restrict,port-forwarding,permitopen="localhost:5432",command="false" ssh-ed25519 `) || !strings.HasSuffix(line, " den") {
		t.Errorf("line = %s", line)
	}
	again, _ := AuthorizedLine(cfg, d)
	if again != line {
		t.Error("den made a second key")
	}
}

func TestSetHost(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{State: dir, Secrets: filepath.Join(dir, "secrets")}
	d, _ := New("dev", "", "")
	if err := os.MkdirAll(cfg.Secrets, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(cfg.Secrets, d.SecretFile())
	if err := os.WriteFile(secret, []byte("postgres://den:p%40ss@10.0.0.5:5432/app?sslmode=disable\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Save(cfg, []Database{d}); err != nil {
		t.Fatal(err)
	}

	if err := SetHost(cfg, "dev", "10.0.0.7:5432"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(secret)
	if got := string(data); got != "postgres://den:p%40ss@10.0.0.7:5432/app?sslmode=disable\n" {
		t.Errorf("got %q", got)
	}
	for host, ok := range map[string]bool{
		"db.example.com": true, "10.0.0.7": true, "[fd00::5]:5432": true, "[fd00::5]": true,
		"evil.example.com/x?host=y": false, "db:70000": false, "db:0": false, "fd00::5": false, "": false,
	} {
		if validHost(host) != ok {
			t.Errorf("validHost(%q) = %v", host, !ok)
		}
	}
}

// Another database of the same server opens with the same role.
func TestQueryDatabase(t *testing.T) {
	cfg := testDB(t, "DEN_TEST_POSTGRES")
	r, err := Query(context.Background(), cfg, "shop", "template1", "SELECT current_database()")
	if err != nil {
		t.Fatal(err)
	}
	if *r.Rows[0][0] != "template1" {
		t.Errorf("database = %s", *r.Rows[0][0])
	}
}

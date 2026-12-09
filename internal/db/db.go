// Package db lets the agent query the user's databases without seeing how
// to reach them.
//
// den keeps each connection string, and the SSH key for a database behind
// a server, in its secrets. The agent asks den, and den runs one statement
// in a read-only transaction with a time limit. The database's own role is
// what keeps it safe: the user gives den a role that can only read.
package db

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/ssh"

	"github.com/unsady/den/internal/atomicfile"
	"github.com/unsady/den/internal/config"
)

// File is the file in den's state with the user's databases.
const File = "databases.json"

// KeyFile is den's SSH key for databases behind a server, in its secrets.
const KeyFile = "db_ssh_key"

// Limits on what one query may take and return.
const (
	Timeout = 30 * time.Second
	MaxRows = 500
	MaxText = 1 << 20
)

// Errors that are the agent's, not the database's.
var (
	ErrUnknown = errors.New("no such database")
	ErrSecret  = errors.New("the connection string is not set")
)

// Database is one the user added.
type Database struct {
	Name string `json:"name"`
	// SSH is the user@host[:port] den reaches the database through, or ""
	// to connect directly.
	SSH string `json:"ssh,omitempty"`
	// HostKey is the SSH server's key den saw the first time, which it
	// expects ever after.
	HostKey string `json:"host_key,omitempty"`
	// About tells the agent what the database holds.
	About string `json:"about,omitempty"`
}

// SecretFile is the secret that holds the connection string.
func (d Database) SecretFile() string { return d.Name + "_db" }

var (
	name   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	sshDst = regexp.MustCompile(`^[a-zA-Z0-9._-]+@[a-zA-Z0-9.-]+(:[0-9]{1,5})?$`)
)

// New checks a database the user describes.
func New(dbName, via, about string) (Database, error) {
	if !name.MatchString(dbName) {
		return Database{}, fmt.Errorf("%q is not a database name: use lowercase letters, digits, and _", dbName)
	}
	if via != "" && !sshDst.MatchString(via) {
		return Database{}, fmt.Errorf("--ssh takes user@host or user@host:port, not %q", via)
	}
	return Database{Name: dbName, SSH: via, About: strings.TrimSpace(about)}, nil
}

// Load reads the user's databases.
func Load(cfg config.Config) ([]Database, error) {
	data, err := os.ReadFile(filepath.Join(cfg.State, File))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []Database
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("%s: %v", File, err)
	}
	return list, nil
}

// Save keeps the user's databases, replacing the old list.
func Save(cfg config.Config, list []Database) error {
	slices.SortFunc(list, func(a, b Database) int { return strings.Compare(a.Name, b.Name) })
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(cfg.State, File), data, 0o600)
}

// Find returns the database with the name.
func Find(cfg config.Config, dbName string) (Database, error) {
	list, err := Load(cfg)
	if err != nil {
		return Database{}, err
	}
	for _, d := range list {
		if d.Name == dbName {
			return d, nil
		}
	}
	return Database{}, fmt.Errorf("%w %q", ErrUnknown, dbName)
}

// Key returns den's SSH key, made the first time it is needed, and the
// public half as a line for authorized_keys.
func Key(cfg config.Config) (ssh.Signer, string, error) {
	path := filepath.Join(cfg.Secrets, KeyFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, "", err
		}
		block, err := ssh.MarshalPrivateKey(private, "den")
		if err != nil {
			return nil, "", err
		}
		data = pem.EncodeToMemory(block)
		if err := os.MkdirAll(cfg.Secrets, 0o700); err != nil {
			return nil, "", err
		}
		if err := atomicfile.Write(path, data, 0o600); err != nil {
			return nil, "", err
		}
	} else if err != nil {
		return nil, "", err
	}

	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %v", KeyFile, err)
	}
	public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	return signer, public + " den", nil
}

// AuthorizedLine is the line for authorized_keys on the database's server:
// den's key may open only the database's port and run nothing.
func AuthorizedLine(cfg config.Config, d Database) (string, error) {
	_, public, err := Key(cfg)
	if err != nil {
		return "", err
	}
	target, err := d.target(cfg)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`restrict,port-forwarding,permitopen="%s",command="false" %s`, target, public), nil
}

// target is the database's host:port as the connection string names it.
func (d Database) target(cfg config.Config) (string, error) {
	pc, err := d.config(cfg)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(pc.Host, fmt.Sprint(pc.Port)), nil
}

func (d Database) config(cfg config.Config) (*pgx.ConnConfig, error) {
	data, err := os.ReadFile(filepath.Join(cfg.Secrets, d.SecretFile()))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s: %w", d.Name, ErrSecret)
	}
	if err != nil {
		return nil, err
	}
	pc, err := pgx.ParseConfig(strings.TrimSpace(string(data)))
	if err != nil {
		// pgx's error may quote the password.
		return nil, fmt.Errorf("%s: the connection string does not parse", d.Name)
	}
	return pc, nil
}

// SetHost points the database's connection string at another host or
// host:port, keeping the rest, such as for a local database whose address
// changes when it restarts. It takes a URL connection string.
func SetHost(cfg config.Config, dbName, host string) error {
	d, err := Find(cfg, dbName)
	if err != nil {
		return err
	}
	path := filepath.Join(cfg.Secrets, d.SecretFile())
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("%s: %w", d.Name, ErrSecret)
	}
	u, err := url.Parse(strings.TrimSpace(string(data)))
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return fmt.Errorf("%s: den changes the host only in a postgres:// connection string; add the database again", d.Name)
	}
	if !validHost(host) {
		return fmt.Errorf("%q is not a host or host:port", host)
	}
	u.Host = host
	return atomicfile.Write(path, []byte(u.String()+"\n"), 0o600)
}

var hostName = regexp.MustCompile(`^[a-zA-Z0-9.-]+$`)

// validHost takes a name or an address, with a port or without, and an
// IPv6 address in brackets.
func validHost(host string) bool {
	name, port, err := net.SplitHostPort(host)
	if err != nil {
		name, port = host, ""
		if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
			name = host[1 : len(host)-1]
		}
	}
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	if net.ParseIP(name) != nil {
		return !strings.Contains(name, ":") || strings.HasPrefix(host, "[")
	}
	return hostName.MatchString(name)
}

// connect opens the database, or another database of the same server
// when database is not "", through its SSH server when it has one. The
// first time, den keeps the server's key in d.HostKey; after that it
// expects the same key.
func (d *Database) connect(ctx context.Context, cfg config.Config, database string) (*pgx.Conn, error) {
	pc, err := d.config(cfg)
	if err != nil {
		return nil, err
	}
	if database != "" {
		pc.Database = database
	}
	pc.ConnectTimeout = 15 * time.Second

	var tunnel *ssh.Client
	if d.SSH != "" {
		tunnel, err = d.dial(cfg)
		if err != nil {
			return nil, err
		}
		pc.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return tunnel.DialContext(ctx, network, addr)
		}
		pc.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	}

	conn, err := pgx.ConnectConfig(ctx, pc)
	if err != nil {
		if tunnel != nil {
			tunnel.Close()
		}
		return nil, fmt.Errorf("%s: %v", d.Name, err)
	}
	if tunnel != nil {
		context.AfterFunc(ctx, func() { tunnel.Close() })
	}
	return conn, nil
}

func (d *Database) dial(cfg config.Config) (*ssh.Client, error) {
	signer, _, err := Key(cfg)
	if err != nil {
		return nil, err
	}
	user, addr, _ := strings.Cut(d.SSH, "@")
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, "22")
	}

	check := func(_ string, _ net.Addr, key ssh.PublicKey) error {
		seen := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
		if d.HostKey == "" {
			d.HostKey = seen
			return nil
		}
		if seen != d.HostKey {
			return fmt.Errorf("%s's SSH key changed: if the server was rebuilt, add the database again", addr)
		}
		return nil
	}
	client, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: check,
		Timeout:         15 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("%s: ssh %s: %v", d.Name, d.SSH, err)
	}
	return client, nil
}

// Result is what a query returned, as text. A NULL is nil.
type Result struct {
	Columns []string    `json:"columns"`
	Rows    [][]*string `json:"rows"`
	// More says the query returned more than den passes on.
	More bool `json:"more,omitempty"`
	// Databases are the server's databases, when a schema has no tables.
	Databases []string `json:"databases,omitempty"`
}

// Check connects to the database once and reports what went wrong. It
// keeps the SSH server's key in d the first time.
func Check(ctx context.Context, cfg config.Config, d *Database) error {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()

	conn, err := d.connect(ctx, cfg, "")
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	return conn.Ping(ctx)
}

// Query runs one statement in a read-only transaction, in another
// database of the same server when database is not "". Which databases
// the role may open is the server's to say.
func Query(ctx context.Context, cfg config.Config, dbName, database, sql string, args ...string) (Result, error) {
	d, err := Find(cfg, dbName)
	if err != nil {
		return Result{}, err
	}
	if d.SSH != "" && d.HostKey == "" {
		return Result{}, fmt.Errorf("%s: den has not reached its SSH server yet; the user runs den db check %s", d.Name, d.Name)
	}

	// Connecting has timeouts of its own; the statement gets its own
	// deadline after, a little past Postgres's, so Postgres's says why.
	conn, err := d.connect(ctx, cfg, database)
	if err != nil {
		// The error may name the role, the host, and the database: den
		// keeps them from the agent, and den db check shows them.
		log.Printf("db %s: %v", d.Name, err)
		return Result{}, fmt.Errorf("den could not connect to %s; the user runs den db check %s to see why", d.Name, d.Name)
	}
	defer conn.Close(context.WithoutCancel(ctx))

	ctx, cancel := context.WithTimeout(ctx, Timeout+5*time.Second)
	defer cancel()

	// den's SELECT takes the transaction's snapshot first, so the agent's
	// statement cannot make it writable: Postgres allows that only before
	// any query. The agent's one statement goes alone, through the
	// extended protocol, which runs no more than one.
	pg := conn.PgConn()
	setup := fmt.Sprintf("BEGIN READ ONLY; SET LOCAL statement_timeout = %d; SELECT 1", Timeout.Milliseconds())
	if err := pg.Exec(ctx, setup).Close(); err != nil {
		return Result{}, err
	}
	defer func() { _ = pg.Exec(context.WithoutCancel(ctx), "ROLLBACK").Close() }()

	params := make([][]byte, len(args))
	for i, a := range args {
		params[i] = []byte(a)
	}
	return read(pg.ExecParams(ctx, sql, params, nil, nil, nil))
}

// read collects up to MaxRows rows and MaxText bytes of text, cutting a
// value that alone passes MaxText.
func read(rr *pgconn.ResultReader) (Result, error) {
	var r Result
	for _, f := range rr.FieldDescriptions() {
		r.Columns = append(r.Columns, f.Name)
	}

	size := 0
	for rr.NextRow() {
		if len(r.Rows) == MaxRows || size > MaxText {
			r.More = true
			continue
		}
		row := make([]*string, len(r.Columns))
		for i, v := range rr.Values() {
			if v == nil {
				continue
			}
			if size+len(v) > MaxText {
				v = v[:max(MaxText-size, 0)]
				r.More = true
			}
			s := string(v)
			row[i] = &s
			size += len(v)
		}
		r.Rows = append(r.Rows, row)
	}
	if _, err := rr.Close(); err != nil {
		return Result{}, err
	}
	if r.Rows == nil {
		r.Rows = [][]*string{}
	}
	return r, nil
}

// schemaSQL lists each table and view with its columns, leaving out
// Postgres's own; $1 keeps one table when it is not empty.
const schemaSQL = `
SELECT c.table_schema || '.' || c.table_name AS "table",
       string_agg(c.column_name || ' ' || c.data_type, ', ' ORDER BY c.ordinal_position) AS columns
FROM information_schema.columns c
WHERE c.table_schema NOT IN ('pg_catalog', 'information_schema')
  AND ($1 = '' OR c.table_name = $1 OR c.table_schema || '.' || c.table_name = $1)
GROUP BY c.table_schema, c.table_name
ORDER BY 1`

// databasesSQL lists the server's databases the role may open.
const databasesSQL = `
SELECT datname FROM pg_database
WHERE NOT datistemplate AND has_database_privilege(datname, 'CONNECT')
ORDER BY 1`

// Schema lists the tables the database's role can see, with their
// columns, or one table when table is not "". With no tables at all, it
// names the server's other databases, where the data may be.
func Schema(ctx context.Context, cfg config.Config, dbName, database, table string) (Result, error) {
	r, err := Query(ctx, cfg, dbName, database, schemaSQL, table)
	if err != nil || len(r.Rows) > 0 || table != "" {
		return r, err
	}
	list, err := Query(ctx, cfg, dbName, database, databasesSQL)
	if err != nil {
		return r, nil
	}
	for _, row := range list.Rows {
		if row[0] != nil {
			r.Databases = append(r.Databases, *row[0])
		}
	}
	return r, nil
}

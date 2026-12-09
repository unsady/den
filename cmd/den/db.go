package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/unsady/den/internal/client"
	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/db"
	"github.com/unsady/den/internal/seed"
)

// dbCommand queries the user's databases through den, and adds, checks,
// and removes them as root.
func dbCommand(cfg config.Config, args []string) error {
	if len(args) == 0 {
		return errors.New("db needs a subcommand: query, schema, ls, add, host, check, or rm")
	}
	switch args[0] {
	case "query":
		fs := flag.NewFlagSet("db query", flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "print JSON")
		database := fs.String("database", "", "another database of the same server")
		rest, err := parse(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) != 2 {
			return errors.New(`db query takes a database and one SQL statement, @file, or @- for stdin`)
		}
		sql, err := readArg(rest[1])
		if err != nil {
			return err
		}
		return dbAsk(cfg, map[string]any{"name": rest[0], "sql": sql, "database": *database}, *asJSON)

	case "schema":
		fs := flag.NewFlagSet("db schema", flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "print JSON")
		database := fs.String("database", "", "another database of the same server")
		rest, err := parse(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) < 1 || len(rest) > 2 {
			return errors.New("db schema takes a database and, optionally, a table")
		}
		table := "*"
		if len(rest) == 2 {
			table = rest[1]
		}
		return dbAsk(cfg, map[string]any{"name": rest[0], "table": table, "database": *database}, *asJSON)

	case "ls", "list":
		var list []db.Database
		if err := client.New(cfg).Do(http.MethodGet, "/db", nil, &list); err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Println("No databases. The user adds one with den db add on their computer.")
		}
		for _, d := range list {
			line := d.Name
			if d.SSH != "" {
				line += "  through ssh " + d.SSH
			}
			if d.About != "" {
				line += "\n    " + strings.ReplaceAll(d.About, "\n", "\n    ")
			}
			fmt.Println(line)
		}
		return nil

	case "add":
		return dbAdd(cfg, args[1:])

	case "check":
		if err := admin(); err != nil {
			return err
		}
		if len(args) != 2 {
			return errors.New("db check takes a database name")
		}
		d, err := db.Find(cfg, args[1])
		if err != nil {
			return err
		}
		return dbCheck(cfg, d)

	case "host":
		if err := admin(); err != nil {
			return err
		}
		if len(args) != 3 {
			return errors.New("db host takes a database name and its new host or host:port")
		}
		if err := db.SetHost(cfg, args[1], args[2]); err != nil {
			return err
		}
		d, err := db.Find(cfg, args[1])
		if err != nil {
			return err
		}
		return dbCheck(cfg, d)

	case "rm", "remove":
		if err := admin(); err != nil {
			return err
		}
		if len(args) != 2 {
			return errors.New("db rm takes a database name")
		}
		list, err := db.Load(cfg)
		if err != nil {
			return err
		}
		kept := slices.DeleteFunc(slices.Clone(list), func(d db.Database) bool { return d.Name == args[1] })
		if len(kept) == len(list) {
			return fmt.Errorf("there is no database %q", args[1])
		}
		if err := db.Save(cfg, kept); err != nil {
			return err
		}
		if err := seed.WriteContext(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "den could not tell the agent about it: %v\n", err)
		}
		os.Remove(filepath.Join(cfg.Secrets, db.Database{Name: args[1]}.SecretFile()))
		return nil
	}
	return fmt.Errorf("unknown db subcommand %q", args[0])
}

func dbAsk(cfg config.Config, req map[string]any, asJSON bool) error {
	var result db.Result
	if err := client.New(cfg).Wait(2*time.Minute).Do(http.MethodPost, "/db/query", req, &result); err != nil {
		return err
	}
	if asJSON {
		return printJSON(result)
	}
	printResult(os.Stdout, result)
	return nil
}

// printResult writes rows as tab-separated lines under a header, with NULL
// for a null and tabs and line breaks escaped.
func printResult(w io.Writer, r db.Result) {
	if len(r.Columns) == 0 {
		fmt.Fprintln(w, "done")
		return
	}
	escape := strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`)
	fmt.Fprintln(w, strings.Join(r.Columns, "\t"))
	for _, row := range r.Rows {
		cells := make([]string, len(row))
		for i, v := range row {
			if v == nil {
				cells[i] = "NULL"
			} else {
				cells[i] = escape.Replace(*v)
			}
		}
		fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
	if len(r.Databases) > 0 {
		fmt.Fprintf(w, "(no tables here; the server's databases, for --database: %s)\n", strings.Join(r.Databases, ", "))
		return
	}
	switch {
	case r.More:
		fmt.Fprintf(w, "(den cut the result at %d rows or %d KB of text; narrow the query or add LIMIT)\n", len(r.Rows), db.MaxText>>10)
	case len(r.Rows) == 1:
		fmt.Fprintln(w, "(1 row)")
	default:
		fmt.Fprintf(w, "(%d rows)\n", len(r.Rows))
	}
}

// dbAddArgs reads den db add's arguments into a database.
func dbAddArgs(args []string) (db.Database, error) {
	fs := flag.NewFlagSet("db add", flag.ContinueOnError)
	via := fs.String("ssh", "", "reach the database through this server: user@host or user@host:port")
	about := fs.String("about", "", "what the database holds, for the agent")
	rest, err := parse(fs, args)
	if err != nil {
		return db.Database{}, err
	}
	if len(rest) != 1 {
		return db.Database{}, errors.New("db add takes a name, and reads the Postgres connection string from stdin")
	}
	return db.New(rest[0], *via, *about)
}

func dbAdd(cfg config.Config, args []string) error {
	if err := admin(); err != nil {
		return err
	}
	d, err := dbAddArgs(args)
	if err != nil {
		return err
	}
	dsn, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(dsn)) == "" {
		return errors.New("the connection string is empty: pass it on stdin")
	}

	list, err := db.Load(cfg)
	if err != nil {
		return err
	}
	list = slices.DeleteFunc(list, func(o db.Database) bool { return o.Name == d.Name })
	if err := writeSecret(cfg, d.SecretFile(), strings.TrimSpace(string(dsn))+"\n"); err != nil {
		return err
	}
	if err := db.Save(cfg, append(list, d)); err != nil {
		return err
	}
	if err := seed.WriteContext(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "den could not tell the agent about it: %v\n", err)
	}
	fmt.Printf("added %s\n", d.Name)
	return dbCheck(cfg, d)
}

// dbCheck connects once and keeps the SSH server's key the first time. When
// den cannot get in through SSH, it shows the line to let it.
func dbCheck(cfg config.Config, d db.Database) error {
	err := db.Check(context.Background(), cfg, &d)
	if d.SSH != "" {
		if save := dbKeep(cfg, d); save != nil {
			err = errors.Join(err, fmt.Errorf("den could not keep the SSH server's key: %w", save))
		}
	}
	if err == nil {
		fmt.Printf("den reached %s. Give it a role that can only read: the agent may run any query that role allows.\n", d.Name)
		return nil
	}
	if d.SSH != "" {
		line, lineErr := db.AuthorizedLine(cfg, d)
		if lineErr == nil {
			user, host, _ := strings.Cut(d.SSH, "@")
			fmt.Printf("\nIf den is not let in yet, add this line to ~%s/.ssh/authorized_keys on %s.\nIt lets den's key open the database's port and nothing else:\n\n%s\n\nThen run den db check %s.\n\n", user, host, line, d.Name)
		}
	}
	return err
}

// dbKeep saves the SSH server's key den saw.
func dbKeep(cfg config.Config, d db.Database) error {
	list, err := db.Load(cfg)
	if err != nil {
		return err
	}
	for i := range list {
		if list[i].Name == d.Name {
			list[i].HostKey = d.HostKey
		}
	}
	return db.Save(cfg, list)
}

// hostDB runs den db in the container: add, check, and rm as root, the
// rest as the agent. add asks for the connection string, so it stays out
// of the shell's history.
func hostDB(c hostConfig, args []string) error {
	if len(args) < 2 {
		return agentExec(c, append([]string{"den"}, args...)...)
	}
	switch args[1] {
	case "add":
		// The arguments are checked first, so a wrong call does not cost
		// the user a pasted secret.
		if _, err := dbAddArgs(args[2:]); err != nil {
			return err
		}
		dsn, err := ask("Postgres connection string", true)
		if err != nil {
			return err
		}
		return inside(c, dsn, args...)
	case "check", "host", "rm", "remove":
		return inside(c, "", args...)
	}
	return agentExec(c, append([]string{"den"}, args...)...)
}

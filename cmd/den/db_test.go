package main

import (
	"strings"
	"testing"

	"github.com/unsady/den/internal/db"
)

func TestPrintResult(t *testing.T) {
	text := func(s string) *string { return &s }
	var b strings.Builder
	printResult(&b, db.Result{
		Columns: []string{"name", "note"},
		Rows:    [][]*string{{text("Sam Rivera"), text("line one\nline\ttwo")}, {text("Alex Kim"), nil}},
	})
	want := "name\tnote\nSam Rivera\tline one\\nline\\ttwo\nAlex Kim\tNULL\n(2 rows)\n"
	if b.String() != want {
		t.Errorf("got\n%q\nwant\n%q", b.String(), want)
	}

	b.Reset()
	printResult(&b, db.Result{Columns: []string{"g"}, Rows: [][]*string{{text("1")}}, More: true})
	if !strings.Contains(b.String(), "den cut the result") {
		t.Errorf("got %q", b.String())
	}

	b.Reset()
	printResult(&b, db.Result{Columns: []string{"table", "columns"}, Rows: [][]*string{}, Databases: []string{"orders", "postgres"}})
	if !strings.Contains(b.String(), "for --database: orders, postgres") {
		t.Errorf("got %q", b.String())
	}
}

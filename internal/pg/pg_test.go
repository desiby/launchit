package pg

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestRoundTrip(t *testing.T) {
	dsn := os.Getenv("LAUNCHIT_TEST_DSN")
	if dsn == "" {
		t.Skip("LAUNCHIT_TEST_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, err := Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tbl := fmt.Sprintf("pgtest_%d", time.Now().UnixNano())
	if _, err := db.Exec(ctx, `CREATE TABLE `+tbl+` (id serial, name text, n int, ok bool, at timestamptz, meta jsonb, list jsonb, opt text)`); err != nil {
		t.Fatal(err)
	}
	defer db.Exec(context.Background(), `DROP TABLE `+tbl)
	now := time.Now().UTC().Truncate(time.Microsecond)
	_, err = db.Exec(ctx, `INSERT INTO `+tbl+` (name,n,ok,at,meta,list,opt) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		"it's \"quoted\"; drop table t;", 42, true, now, map[string]int{"a": 1}, []string{"x", "y"}, (*string)(nil))
	if err != nil {
		t.Fatal(err)
	}
	var (
		name string
		n    int
		ok   bool
		at   time.Time
		meta map[string]int
		list []string
		opt  *string
	)
	if err := db.QueryRow(ctx, `SELECT name,n,ok,at,meta,list,opt FROM `+tbl).Scan(&name, &n, &ok, &at, &meta, &list, &opt); err != nil {
		t.Fatal(err)
	}
	if name != "it's \"quoted\"; drop table t;" || n != 42 || !ok || !at.Equal(now) || meta["a"] != 1 || len(list) != 2 || opt != nil {
		t.Fatalf("mismatch: %q %d %v %v %v %v %v", name, n, ok, at, meta, list, opt)
	}
	// Query errors surface from Query/QueryRow, not later.
	if _, err := db.Query(ctx, `SELECT * FROM nope`); err == nil {
		t.Fatal("expected error")
	}
	if err := db.QueryRow(ctx, `SELECT 1 WHERE false`).Scan(&n); err != ErrNoRows {
		t.Fatalf("expected ErrNoRows, got %v", err)
	}
	// Multi-statement scripts in a transaction.
	err = db.WithTx(ctx, func(tx *Tx) error {
		return tx.ExecScript(ctx, `UPDATE `+tbl+` SET n=1; UPDATE `+tbl+` SET n=n+1;`)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `SELECT n FROM `+tbl).Scan(&n); err != nil || n != 2 {
		t.Fatalf("script: n=%d err=%v", n, err)
	}
	// Sessions hold advisory locks.
	s, err := db.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var got bool
	if err := s.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, 99887766).Scan(&got); err != nil || !got {
		t.Fatalf("advisory lock: %v %v", got, err)
	}
	if !IsUniqueViolation(fmt.Errorf("wrapped: %w", func() error {
		db.Exec(ctx, `CREATE UNIQUE INDEX ON `+tbl+` (name)`)
		_, err := db.Exec(ctx, `INSERT INTO `+tbl+` (name) SELECT name FROM `+tbl)
		return err
	}())) {
		t.Fatal("expected unique violation")
	}
}

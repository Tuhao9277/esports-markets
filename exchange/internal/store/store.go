// Package store opens the SQLite database of the dev profile and applies
// contracts/db/schema.sql. It is shared infrastructure: any module may import
// it, but a module only writes the tables schema.sql assigns to it.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"path/filepath"
	"sync/atomic"

	_ "modernc.org/sqlite"
)

// Schema is a copy of contracts/db/schema.sql; a test keeps the two identical.
//
//go:embed schema.sql
var Schema string

// Open opens (and creates) the database file and applies the schema.
func Open(path string) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_txlock=immediate", filepath.ToSlash(path))
	return open(dsn, 4)
}

var memSeq atomic.Int64

// OpenMemory opens a private in-memory database with the schema applied.
// For tests.
func OpenMemory() (*sql.DB, error) {
	dsn := fmt.Sprintf("file:esm_mem_%d?mode=memory&cache=shared&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_txlock=immediate", memSeq.Add(1))
	return open(dsn, 1)
}

func open(dsn string, maxConns int) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxConns)
	if _, err := db.Exec(Schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return db, nil
}

// Tx runs fn in a write transaction and commits if fn returns nil.
func Tx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

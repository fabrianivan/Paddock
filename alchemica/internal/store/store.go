// Package store is alchemica's database: SQLite for personal use and tests, Postgres for the
// shared group server. Both get the same tables from one baseline schema (schema.go).
//
// Times are Unix seconds as float64, and JSON values are stored as text, so the two databases
// behave the same.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // the "sqlite" database/sql driver (no C compiler needed)
)

// LocalUserID is the built-in user personal mode runs as.
const LocalUserID = "local"

// Store is an open database.
type Store struct {
	DB       *sql.DB
	postgres bool
	// Now returns the current time in Unix seconds; tests replace it.
	Now func() float64
}

// Open opens (and, for SQLite, creates) the database at target and brings its schema up to date.
// target is a SQLite file's path, or a sqlite:// or postgresql:// URL (see dsn.go).
func Open(target string) (*Store, error) {
	s := &Store{Now: func() float64 { return float64(time.Now().UnixNano()) / 1e9 }}
	t, err := resolve(target)
	if err != nil {
		return nil, err
	}
	s.postgres = t.driver == "pgx"
	db, err := openDB(t)
	if err != nil {
		return nil, err
	}
	s.DB = db
	if s.postgres { // the pool SQLAlchemy gave the Python version: 5 kept, up to 15 at once
		db.SetMaxOpenConns(15)
		db.SetMaxIdleConns(5)
	} else {
		db.SetMaxOpenConns(8) // readers run side by side (WAL); writers queue up (see sqliteTarget)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Processes that open a new SQLite database at the same moment can find it busy while one of
	// them switches it to WAL mode: SQLite says so at once instead of waiting, as waiting could
	// deadlock. They try again; once the database exists this never happens.
	for wait := 10 * time.Millisecond; ; wait = min(2*wait, 500*time.Millisecond) {
		err = db.PingContext(ctx)
		if err != nil {
			err = fmt.Errorf("opening the database: %w", err)
		} else {
			err = s.migrate(ctx)
		}
		if err == nil || s.postgres || !isBusy(err) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
			continue
		}
		break
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// isBusy reports whether SQLite refused because another connection holds the lock it needs.
func isBusy(err error) bool {
	var coded interface{ Code() int }
	return errors.As(err, &coded) && coded.Code()&0xff == 5 // SQLITE_BUSY, and its extended codes
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

// Postgres reports whether this is a Postgres database (otherwise SQLite).
func (s *Store) Postgres() bool { return s.postgres }

// q rewrites ? placeholders to $1, $2, … for Postgres.
func (s *Store) q(query string) string {
	if !s.postgres {
		return query
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteByte(query[i])
	}
	return b.String()
}

func (s *Store) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return s.DB.ExecContext(ctx, s.q(query), args...)
}

func (s *Store) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return s.DB.QueryContext(ctx, s.q(query), args...)
}

func (s *Store) queryRow(ctx context.Context, query string, args ...any) *sql.Row {
	return s.DB.QueryRowContext(ctx, s.q(query), args...)
}

// tx runs fn in a transaction, rolling back if it returns an error.
func (s *Store) tx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// IsUnique reports whether err is a unique-constraint violation (a duplicate key).
func IsUnique(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "SQLSTATE 23505") ||
		strings.Contains(msg, "duplicate key value")
}

// ---- JSON columns ------------------------------------------------------------------------------

// toJSON encodes a value for a JSON column; nil stays NULL.
func toJSON(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// fromJSON decodes a JSON column into dst; NULL leaves dst untouched.
func fromJSON(src sql.NullString, dst any) error {
	if !src.Valid || src.String == "" {
		return nil
	}
	return json.Unmarshal([]byte(src.String), dst)
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

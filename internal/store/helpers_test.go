package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// testKey is base64 of bytes 0..31.
const testKey = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="

var ctx = context.Background()

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir, testKey)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func newStore(t *testing.T) *Store { return open(t, t.TempDir()) }

// clock lets a test move the store's time.
type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func withClock(s *Store, t time.Time) *clock {
	c := &clock{t: t}
	s.now = c.now
	return c
}

func count(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func wantStatus(t *testing.T, err error, status int) {
	t.Helper()
	var v *ValidationError
	if status == 0 {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return
	}
	if !errors.As(err, &v) || v.Status != status {
		t.Fatalf("want ValidationError %d, got %v", status, err)
	}
}

func p[T any](v T) *T { return &v }

func set[T any](v T) *sql.Null[T] { return &sql.Null[T]{V: v, Valid: true} }

func null[T any]() *sql.Null[T] { return &sql.Null[T]{} }

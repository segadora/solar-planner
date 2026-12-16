// Package dbtest gives each test a fresh, migrated PostgreSQL database on the
// server TEST_DATABASE_URL points at (any database there; the user must be
// allowed to create databases). Without it the tests that need a database
// are skipped, except in CI, where that fails them: a pipeline without the
// database would otherwise pass without running them.
//
//	docker run -d --name solar-test-pg -e POSTGRES_PASSWORD=postgres -p 127.0.0.1:55432:5432 postgres:19-alpine
//	TEST_DATABASE_URL=postgres://postgres:postgres@localhost:55432/postgres?sslmode=disable go test ./...
//
// The migrated schema is built once into a template database named after a
// hash of the migrations (kept on the server for the next run); every test
// database is a copy of it, which takes milliseconds.
package dbtest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"solar-planner/internal/db"
)

var (
	templateOnce sync.Once
	templateName string
	templateErr  error
	createMu     sync.Mutex // CREATE DATABASE ... TEMPLATE refuses concurrent copies
)

// URL is TEST_DATABASE_URL, or skips (fails in CI) when it is not set.
func URL(t testing.TB) string {
	t.Helper()
	u := os.Getenv("TEST_DATABASE_URL")
	if u == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_DATABASE_URL isn't set")
		}
		t.Skip("TEST_DATABASE_URL isn't set")
	}
	return u
}

// withDatabase is adminURL pointing at the database name.
func withDatabase(adminURL, name string) (string, error) {
	u, err := url.Parse(adminURL)
	if err != nil {
		return "", fmt.Errorf("invalid TEST_DATABASE_URL: %w", err)
	}
	u.Path = "/" + name
	return u.String(), nil
}

func ensureTemplate(admin *sql.DB, adminURL string) (string, error) {
	templateOnce.Do(func() {
		h := sha256.New()
		for _, m := range db.Migrations() {
			h.Write([]byte(m))
		}
		name := "solar_tmpl_" + hex.EncodeToString(h.Sum(nil))[:16]
		ctx := context.Background()
		// Test binaries of several packages run at once; one builds it.
		conn, err := admin.Conn(ctx)
		if err != nil {
			templateErr = err
			return
		}
		defer func() { _ = conn.Close() }()
		if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(7262341)`); err != nil {
			templateErr = err
			return
		}
		defer func() { _, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock(7262341)`) }()
		var exists bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, name).Scan(&exists); err != nil {
			templateErr = err
			return
		}
		if exists {
			templateName = name
			return
		}
		building := name + "_building"
		_, _ = conn.ExecContext(ctx, `DROP DATABASE IF EXISTS `+building)
		if _, err := conn.ExecContext(ctx, `CREATE DATABASE `+building); err != nil {
			templateErr = err
			return
		}
		dsn, err := withDatabase(adminURL, building)
		if err != nil {
			templateErr = err
			return
		}
		d, err := db.Open(dsn)
		if err != nil {
			templateErr = err
			return
		}
		_ = d.Close()
		// Renamed only once complete, so a crash never leaves a half-built template.
		if _, err := conn.ExecContext(ctx, `ALTER DATABASE `+building+` RENAME TO `+name); err != nil {
			templateErr = err
			return
		}
		templateName = name
	})
	return templateName, templateErr
}

// New is a fresh database with the current schema, dropped when the test ends.
func New(t testing.TB) *sql.DB {
	t.Helper()
	d, _ := NewWithURL(t)
	return d
}

// NewWithURL is New that also returns the database's connection string, for
// tests that open more connections of their own.
func NewWithURL(t testing.TB) (*sql.DB, string) {
	t.Helper()
	adminURL := URL(t)
	admin, err := db.Connect(adminURL)
	if err != nil {
		t.Fatalf("connect to the test database server: %v", err)
	}
	tmpl, err := ensureTemplate(admin, adminURL)
	if err != nil {
		_ = admin.Close()
		t.Fatalf("build the template database: %v", err)
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	name := "test_" + strings.ToLower(hex.EncodeToString(b))
	createMu.Lock()
	_, err = admin.Exec(`CREATE DATABASE ` + name + ` TEMPLATE ` + tmpl)
	createMu.Unlock()
	if err != nil {
		_ = admin.Close()
		t.Fatalf("create the test database: %v", err)
	}
	dsn, err := withDatabase(adminURL, name)
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Connect(dsn)
	if err != nil {
		t.Fatalf("connect to the test database: %v", err)
	}
	t.Cleanup(func() {
		_ = d.Close()
		if _, err := admin.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`); err != nil {
			t.Logf("drop the test database %s: %v", name, err)
		}
		_ = admin.Close()
	})
	return d, dsn
}

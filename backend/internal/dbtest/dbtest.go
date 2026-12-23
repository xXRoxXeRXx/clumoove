// Package dbtest gives tests PostgreSQL databases of their own. It does not
// import internal/db, so that the tests of that package can use it as well.
package dbtest

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	_ "github.com/lib/pq"
)

// New creates a database that is loaded from db/schema.sql, as a deployment does
// before the first start, and returns its connection string. The caller runs
// db.InitDB on it and closes its connections before the test ends.
func New(t testing.TB) string {
	t.Helper()
	dsn := NewEmpty(t)
	schema, err := os.ReadFile(schemaPath(t))
	if err != nil {
		t.Fatal(err)
	}
	database := open(t, dsn)
	defer database.Close()
	if _, err := database.Exec(string(schema)); err != nil {
		t.Fatalf("load schema.sql: %v", err)
	}
	return dsn
}

// NewEmpty creates a database without any tables and returns its connection
// string. The database is dropped when the test ends.
//
// DATABASE_URL names the server and a role that may create databases. Without it
// the test is skipped, except in CI, where a skipped test would look like a pass.
func NewEmpty(t testing.TB) string {
	t.Helper()
	serverDSN := os.Getenv("DATABASE_URL")
	if serverDSN == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("DATABASE_URL is not set; database tests must not be skipped in CI")
		}
		t.Skip("DATABASE_URL not set; skipping database test")
	}
	name := "clumoove_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	dsn, err := withDatabase(serverDSN, name)
	if err != nil {
		t.Fatal(err)
	}
	server := open(t, serverDSN)
	t.Cleanup(func() { _ = server.Close() })
	// Unlike the default template, template0 can be copied by several tests at once.
	if _, err := server.Exec("CREATE DATABASE " + name + " TEMPLATE template0"); err != nil {
		t.Fatalf("create test database: %v", err)
	}
	t.Cleanup(func() {
		if _, err := server.Exec("DROP DATABASE " + name + " WITH (FORCE)"); err != nil {
			t.Errorf("drop test database: %v", err)
		}
	})
	return dsn
}

func open(t testing.TB, dsn string) *sql.DB {
	t.Helper()
	database, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	return database
}

// withDatabase replaces the database in a connection string of either form.
func withDatabase(dsn, name string) (string, error) {
	if !strings.Contains(dsn, "://") {
		return dsn + " dbname=" + name, nil
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	parsed.Path = "/" + name
	return parsed.String(), nil
}

// schemaPath finds db/schema.sql from the package directory that a test runs in.
func schemaPath(t testing.TB) string {
	t.Helper()
	directory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		path := filepath.Join(directory, "db", "schema.sql")
		if _, err := os.Stat(path); err == nil {
			return path
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			t.Fatal("db/schema.sql not found")
		}
		directory = parent
	}
}

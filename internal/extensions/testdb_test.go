package extensions

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const tenantMigration = "012_tenants.sql"

// testDB is a fresh database with migrations 001-011 applied the way an
// installation applies them: by echopbx_migrator, with echopbx_app relying on
// default privileges and explicit grants.
type testDB struct {
	t *testing.T
	// migrator owns the schema; tests use it to seed and inspect rows.
	migrator *sql.DB
	// repo runs as echopbx_app, like the gateway.
	repo *Repository
}

func newTestDB(t *testing.T) *testDB {
	t.Helper()
	raw := os.Getenv("ECHOPBX_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("ECHOPBX_TEST_DATABASE_URL is not set (see scripts/test-db.sh)")
	}
	base, err := url.Parse(raw)
	if err != nil {
		t.Fatal("ECHOPBX_TEST_DATABASE_URL is not a URL")
	}
	if host := base.Hostname(); host != "127.0.0.1" && host != "localhost" && host != "::1" {
		t.Fatalf("database tests only run against a loopback server, not %q", host)
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	name := "echopbx_test_" + hex.EncodeToString(suffix)

	admin := openDB(t, *base, "", "")
	mustExec(t, admin, `CREATE DATABASE `+name+` OWNER echopbx_migrator`)
	t.Cleanup(func() {
		if _, err := admin.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
		admin.Close()
	})

	password, _ := base.User.Password()
	migrator := openDB(t, *base, name, "echopbx_migrator:"+password)
	app := openDB(t, *base, name, "echopbx_app:"+password)
	t.Cleanup(func() { migrator.Close(); app.Close() })

	mustExec(t, migrator, `GRANT USAGE ON SCHEMA public TO echopbx_app`)
	mustExec(t, migrator, `ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO echopbx_app`)

	d := &testDB{t: t, migrator: migrator, repo: &Repository{db: app}}
	files, err := filepath.Glob("../../db/migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations found: %v", err)
	}
	sort.Strings(files)
	for _, file := range files {
		if filepath.Base(file) < tenantMigration {
			d.applyFile(file)
		}
	}
	return d
}

// migrate applies 012, after the test has seeded any legacy rows.
func (d *testDB) migrate() *testDB {
	d.t.Helper()
	// Default privileges must not be what grants access to the new tables: a
	// superuser applying the migration would not have them.
	mustExec(d.t, d.migrator, `ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE SELECT, INSERT, UPDATE, DELETE ON TABLES FROM echopbx_app`)
	d.applyFile(filepath.Join("../../db/migrations", tenantMigration))
	return d
}

func (d *testDB) applyFile(path string) {
	d.t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.migrator.ExecContext(context.Background(), string(body)); err != nil {
		d.t.Fatalf("apply %s: %v", filepath.Base(path), err)
	}
}

// value returns the single column of the single row a query selects.
func (d *testDB) value(query string, args ...any) string {
	d.t.Helper()
	var out sql.NullString
	if err := d.migrator.QueryRow(query, args...).Scan(&out); err != nil {
		d.t.Fatalf("%s: %v", strings.TrimSpace(query), err)
	}
	return out.String
}

func openDB(t *testing.T, base url.URL, name, userPassword string) *sql.DB {
	t.Helper()
	if name != "" {
		base.Path = "/" + name
	}
	if userPassword != "" {
		user, password, _ := strings.Cut(userPassword, ":")
		base.User = url.UserPassword(user, password)
	}
	db, err := sql.Open("postgres", base.String())
	if err != nil {
		t.Fatal("open test database")
	}
	db.SetMaxOpenConns(5)
	return db
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

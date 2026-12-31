// Package testdb gives tests a throwaway PostgreSQL database set up the way an
// installation is: migrations applied by echopbx_migrator, the gateway
// connecting as echopbx_app. Only tests import it.
package testdb

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	_ "github.com/lib/pq"
)

// TenantMigration is the first migration that Migrate applies.
const TenantMigration = "012_tenants.sql"

type DB struct {
	// Migrator owns the schema; tests use it to seed and inspect rows.
	Migrator *sql.DB
	// App is connected as echopbx_app.
	App *sql.DB
	// Config points the gateway at this database.
	Config config.Config
}

// New creates a database with the migrations before TenantMigration applied, so
// a test can seed legacy rows. It skips when ECHOPBX_TEST_DATABASE_URL is unset.
func New(t *testing.T) *DB {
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

	admin := open(t, *base)
	mustExec(t, admin, `CREATE DATABASE `+name+` OWNER echopbx_migrator`)
	t.Cleanup(func() {
		if _, err := admin.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
		admin.Close()
	})

	password, _ := base.User.Password()
	target := *base
	target.Path = "/" + name
	target.User = url.UserPassword("echopbx_migrator", password)
	migrator := open(t, target)
	target.User = url.UserPassword("echopbx_app", password)
	app := open(t, target)
	t.Cleanup(func() { migrator.Close(); app.Close() })

	mustExec(t, migrator, `GRANT USAGE ON SCHEMA public TO echopbx_app`)
	mustExec(t, migrator, `ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO echopbx_app`)

	port, err := strconv.Atoi(base.Port())
	if err != nil {
		t.Fatal("ECHOPBX_TEST_DATABASE_URL needs a port")
	}
	d := &DB{Migrator: migrator, App: app}
	d.Config.Database.Host, d.Config.Database.Port, d.Config.Database.Name = base.Hostname(), port, name
	d.Config.Database.User, d.Config.Database.Password, d.Config.Database.SSLMode = "echopbx_app", password, "disable"
	for _, file := range migrations(t) {
		if filepath.Base(file) < TenantMigration {
			d.apply(t, file)
		}
	}
	return d
}

// Migrate applies the tenant migration and everything after it.
func (d *DB) Migrate(t *testing.T) *DB {
	t.Helper()
	d.MigrateBefore(t, "999")
	return d
}

// MigrateBefore applies the tenant migration and those after it that sort before
// stop, so a test can seed rows that a later migration must carry over.
func (d *DB) MigrateBefore(t *testing.T, stop string) {
	t.Helper()
	// Default privileges must not be what grants access to the new tables: a
	// superuser applying the migration would not have them.
	mustExec(t, d.Migrator, `ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE SELECT, INSERT, UPDATE, DELETE ON TABLES FROM echopbx_app`)
	for _, file := range migrations(t) {
		if name := filepath.Base(file); name >= TenantMigration && name < stop {
			d.apply(t, file)
		}
	}
}

// MigrateFrom applies the migrations from start on, after MigrateBefore(start).
func (d *DB) MigrateFrom(t *testing.T, start string) {
	t.Helper()
	for _, file := range migrations(t) {
		if filepath.Base(file) >= start {
			d.apply(t, file)
		}
	}
}

func (d *DB) apply(t *testing.T, path string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Migrator.Exec(string(body)); err != nil {
		t.Fatalf("apply %s: %v", filepath.Base(path), err)
	}
}

func migrations(t *testing.T) []string {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the migrations")
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(self), "../../db/migrations/*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations found: %v", err)
	}
	sort.Strings(files)
	return files
}

func open(t *testing.T, target url.URL) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", target.String())
	if err != nil {
		t.Fatal("open test database")
	}
	db.SetMaxOpenConns(5)
	return db
}

func mustExec(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

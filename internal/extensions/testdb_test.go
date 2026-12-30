package extensions

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/testdb"
)

// testDB is a fresh database from internal/testdb with a repository on it.
type testDB struct {
	t    *testing.T
	base *testdb.DB
	// migrator owns the schema; tests use it to seed and inspect rows.
	migrator *sql.DB
	// repo runs as echopbx_app, like the gateway.
	repo *Repository
}

func newTestDB(t *testing.T) *testDB {
	t.Helper()
	base := testdb.New(t)
	return &testDB{t: t, base: base, migrator: base.Migrator, repo: &Repository{db: base.App}}
}

// migrate applies 012, after the test has seeded any legacy rows.
func (d *testDB) migrate() *testDB {
	d.t.Helper()
	d.base.Migrate(d.t)
	return d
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

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// sender is an account that may invite anyone into any tenant.
func (d *testDB) sender() string {
	d.t.Helper()
	return d.value(`INSERT INTO users(email,display_name,password_hash,platform_admin) VALUES('sender@example.test','Sender','!',TRUE) RETURNING id::text`)
}

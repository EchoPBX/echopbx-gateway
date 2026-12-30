package asteriskrealtime

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/testdb"
)

func newScratch(t *testing.T, tenantContexts bool) (*Projector, *testdb.DB) {
	t.Helper()
	db := testdb.NewRealtime(t)
	cfg := db.Config
	cfg.AsteriskRealtime.TenantContexts = tenantContexts
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p, db
}

func dump(t *testing.T, db *testdb.DB, query string) string {
	t.Helper()
	var out string
	if err := db.Migrator.QueryRow(query).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

const configRows = `SELECT coalesce(string_agg(concat_ws(' ',cat_metric,var_metric,commented,category,var_name,var_val), E'\n' ORDER BY cat_metric),'') FROM ast_config WHERE filename='echopbx_dialplan.conf'`

func TestSyncContextsReplacesOnlyItsOwnFile(t *testing.T) {
	p, db := newScratch(t, true)
	if _, err := db.Migrator.Exec(`INSERT INTO ast_config(filename,category,var_name,var_val) VALUES('other.conf','general','a','b')`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := p.SyncContexts(ctx, []string{"echopbx-t002-internal", "echopbx-inbound", "echopbx-inbound"}); err != nil {
		t.Fatal(err)
	}
	want := "1 0 0 echopbx-inbound switch Realtime/echopbx-inbound@extensions\n2 0 0 echopbx-t002-internal switch Realtime/echopbx-t002-internal@extensions"
	if got := dump(t, db, configRows); got != want {
		t.Fatalf("rows:\n%s", got)
	}
	for _, bad := range []string{"default", "echopbx-x]\n[y", "echopbx-"} {
		if err := p.SyncContexts(ctx, []string{"echopbx-ok", bad}); err == nil {
			t.Errorf("accepted context %q", bad)
		}
	}
	if got := dump(t, db, configRows); got != want {
		t.Fatalf("a refused sync changed rows:\n%s", got)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.SyncContexts(ctx, []string{"echopbx-a", "echopbx-b"}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := dump(t, db, `SELECT count(*)::text FROM ast_config WHERE filename='echopbx_dialplan.conf'`); got != "2" {
		t.Errorf("concurrent syncs left %s rows", got)
	}
	if err := p.SyncContexts(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := dump(t, db, `SELECT string_agg(filename,',') FROM ast_config`); got != "other.conf" {
		t.Errorf("remaining files: %s", got)
	}
}

func TestDeleteTenantDialplanRemovesOnlyThatTenantsRoutes(t *testing.T) {
	p, db := newScratch(t, true)
	if _, err := db.Migrator.Exec(`INSERT INTO extensions(context,exten,priority,app,appdata) SELECT c,'1',1,'Hangup','' FROM unnest(ARRAY['echopbx-internal','echopbx-t002-internal','echopbx-t002-inbound','echopbx-t003-internal','from-trunk']) c`); err != nil {
		t.Fatal(err)
	}
	for _, number := range []int{0, 1, 1000} {
		if err := p.DeleteTenantDialplan(context.Background(), number); err == nil {
			t.Errorf("accepted tenant %d", number)
		}
	}
	if err := p.DeleteTenantDialplan(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	if got := dump(t, db, `SELECT string_agg(context,',' ORDER BY context) FROM extensions`); got != "echopbx-internal,echopbx-t003-internal,from-trunk" {
		t.Errorf("remaining: %s", got)
	}
}

func TestValidateSchemaChecksAstConfigOnlyWithTenantContexts(t *testing.T) {
	for _, revoke := range []string{`REVOKE INSERT ON ast_config FROM echopbx_app`, `REVOKE USAGE ON SEQUENCE ast_config_id_seq FROM echopbx_app`, `DROP TABLE ast_config`} {
		on, db := newScratch(t, true)
		if err := on.ValidateSchema(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Migrator.Exec(revoke); err != nil {
			t.Fatal(err)
		}
		if err := on.ValidateSchema(context.Background()); err == nil || !strings.Contains(err.Error(), "ast_config") {
			t.Errorf("%s: error=%v", revoke, err)
		}
		off, err := New(db.Config)
		if err != nil {
			t.Fatal(err)
		}
		if err := off.ValidateSchema(context.Background()); err != nil {
			t.Errorf("flag off after %s: %v", revoke, err)
		}
		_ = off.Close()
	}
}

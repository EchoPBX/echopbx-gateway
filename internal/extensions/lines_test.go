package extensions

import (
	"context"
	"slices"
	"testing"
)

func TestLinesAndOutsideCallersStayInTheirTenant(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	b := d.tenant("Bravo").ID

	secret := []byte{1, 2, 3}
	mustExec(t, d.migrator, `INSERT INTO sip_trunks(tenant_id,name,provider,sip_domain,auth_type,auth_username,secret_ciphertext) VALUES($1,'Line A','gxw4108','','credentials','8000000001',$2)`, a, secret)
	mustExec(t, d.migrator, `INSERT INTO sip_trunks(tenant_id,name,provider,sip_domain,auth_type,auth_username,secret_ciphertext) VALUES($1,'Line B','gxw4108','','credentials','8000000002',$2)`, b, secret)
	mustExec(t, d.migrator, `INSERT INTO sip_trunks(tenant_id,name,provider,sip_domain,auth_type) VALUES($1,'Plain trunk','generic','sip.example.test','ip_acl')`, a)

	extA := d.extension(a, "2001", "echopbx_2001")
	d.extension(b, "2001", "echopbx_t002_2001")
	mustExec(t, d.migrator, `UPDATE extensions SET outside_calls_enabled=TRUE WHERE id=$1`, extA)

	lines, err := d.repo.Lines(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || lines[0].Name != "Line A" || lines[0].Username != "8000000001" || !slices.Equal(lines[0].Ciphertext, secret) {
		t.Fatalf("tenant A lines = %+v", lines)
	}
	if other, err := d.repo.Lines(ctx, b); err != nil || len(other) != 1 || other[0].Name != "Line B" {
		t.Fatalf("tenant B lines = %+v, err %v", other, err)
	}

	callersA, err := d.repo.OutsideCallers(ctx, a)
	if err != nil || !slices.Equal(callersA, []string{"echopbx_2001"}) {
		t.Fatalf("tenant A outside callers = %v, err %v", callersA, err)
	}
	callersB, err := d.repo.OutsideCallers(ctx, b)
	if err != nil || len(callersB) != 0 {
		t.Fatalf("tenant B outside callers = %v, err %v", callersB, err)
	}

	names, err := d.repo.AsteriskContextNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"echopbx-t001-inbound", "echopbx-t002-inbound"} {
		if !slices.Contains(names, want) {
			t.Fatalf("context names %v lack %s", names, want)
		}
	}

	_, err = d.migrator.Exec(`INSERT INTO sip_trunks(tenant_id,name,provider,sip_domain,auth_type,auth_username,secret_ciphertext) VALUES($1,'Duplicate line','gxw4108','','credentials','8000000001',$2)`, b, secret)
	wantPQ(t, err, "23505")
}

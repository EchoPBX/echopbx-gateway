package extensions

import "testing"

func TestMigrationPutsExistingLinesOnAGateway(t *testing.T) {
	d := newTestDB(t)
	// 016 must find lines made before it, so seed between 015 and 016.
	d.base.MigrateBefore(t, "016")
	tenant := d.value(`SELECT id::text FROM tenants WHERE number=1`)
	for i := range 9 {
		mustExec(t, d.migrator, `INSERT INTO sip_trunks(name,provider,auth_type,auth_username,secret_ciphertext,sip_domain,tenant_id) VALUES($1,'gxw4108','credentials',$2,'\x00','',$3::uuid)`,
			"Line "+string(rune('A'+i)), "800000000"+string(rune('0'+i)), tenant)
	}
	d.base.MigrateFrom(t, "016")
	got := d.value(`SELECT string_agg(g.name||':'||s.port, ',' ORDER BY s.name) FROM sip_trunks s JOIN gateways g ON g.id=s.gateway_id`)
	want := "GXW4108:1,GXW4108:2,GXW4108:3,GXW4108:4,GXW4108:5,GXW4108:6,GXW4108:7,GXW4108:8,GXW4108 2:1"
	if got != want {
		t.Fatalf("placed %s", got)
	}
}

func TestMigrationMakesLinesGeneric(t *testing.T) {
	d := newTestDB(t)
	d.base.MigrateBefore(t, "017")
	tenant := d.value(`SELECT id::text FROM tenants WHERE number=1`)
	mustExec(t, d.migrator, `WITH g AS (INSERT INTO gateways(tenant_id,name) VALUES($1::uuid,'Office') RETURNING id)
		INSERT INTO sip_trunks(name,provider,auth_type,auth_username,secret_ciphertext,sip_domain,tenant_id,gateway_id,port) SELECT 'Front','gxw4108','credentials','8000000000','\x00','',$1::uuid,g.id,1 FROM g`, tenant)
	d.base.MigrateFrom(t, "017")
	if got := d.value(`SELECT s.provider||' '||g.model||' '||g.port_count FROM sip_trunks s JOIN gateways g ON g.id=s.gateway_id`); got != "pstn gxw4108 8" {
		t.Fatalf("after 017: %s", got)
	}
}

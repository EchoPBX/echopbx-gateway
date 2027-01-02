package testdb

import "testing"

// realtimeSchema is the subset of Asterisk's Realtime tables EchoPBX writes.
const realtimeSchema = `
CREATE TABLE ps_aors (id TEXT PRIMARY KEY, max_contacts INT, remove_existing TEXT, contact VARCHAR(255), outbound_proxy VARCHAR(255));
CREATE TABLE ps_auths (id TEXT PRIMARY KEY, auth_type TEXT, username TEXT, password TEXT);
CREATE TABLE ps_endpoints (id TEXT PRIMARY KEY, transport TEXT, aors TEXT, auth TEXT, context TEXT, disallow TEXT, allow TEXT, direct_media TEXT, webrtc TEXT, dtls_auto_generate_cert TEXT, set_var TEXT, rtp_symmetric TEXT, force_rport TEXT, rewrite_contact TEXT, identify_by TEXT, allow_transfer TEXT, allow_subscribe TEXT, trust_id_inbound TEXT, dtmf_mode TEXT, outbound_auth VARCHAR(255), outbound_proxy VARCHAR(255), from_domain VARCHAR(40), moh_suggest VARCHAR(80));
CREATE TABLE ps_contacts (id TEXT, endpoint TEXT);
CREATE TABLE extensions (id BIGSERIAL PRIMARY KEY, context VARCHAR(40), exten VARCHAR(40), priority INT, app VARCHAR(40), appdata VARCHAR(256));
CREATE TABLE ast_config (id BIGSERIAL PRIMARY KEY, cat_metric INT NOT NULL DEFAULT 0, var_metric INT NOT NULL DEFAULT 0, commented INT NOT NULL DEFAULT 0, filename VARCHAR(128) NOT NULL, category VARCHAR(128) NOT NULL, var_name VARCHAR(128) NOT NULL, var_val VARCHAR(512) NOT NULL);
GRANT USAGE ON SCHEMA public TO echopbx_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO echopbx_app;
GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO echopbx_app;
`

// NewRealtime creates a scratch Asterisk Realtime database. Config's
// AsteriskRealtimeDatabase connects to it as echopbx_app.
func NewRealtime(t *testing.T) *DB {
	t.Helper()
	d := New(t)
	mustExec(t, d.Migrator, `DROP SCHEMA public CASCADE`)
	mustExec(t, d.Migrator, `CREATE SCHEMA public`)
	mustExec(t, d.Migrator, realtimeSchema)
	r, app := &d.Config.AsteriskRealtimeDatabase, d.Config.Database
	r.Host, r.Port, r.Name, r.User, r.Password, r.SSLMode = app.Host, app.Port, app.Name, app.User, app.Password, app.SSLMode
	return d
}

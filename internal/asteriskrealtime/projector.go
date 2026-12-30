// Package asteriskrealtime translates EchoPBX configuration into Asterisk's
// PJSIP Realtime tables. EchoPBX remains the canonical source of truth.
package asteriskrealtime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/lib/pq"
)

// Endpoint is the small, validated product-level subset needed to create one
// browser-capable PJSIP endpoint. Credentials are only passed to the writer;
// callers must persist them encrypted in the EchoPBX database.
type Endpoint struct {
	ID        string
	Extension string
	Username  string
	Password  string
	Transport string
	Context   string
	// SkipDialplan leaves an existing EchoPBX route in place. Extension
	// provisioning uses it once EchoPBX, rather than this projector, owns the
	// route for that number.
	SkipDialplan bool
	// External is a plain SIP phone rather than the browser softphone.
	External bool
	// RouteTarget is the endpoint id the default route rings when it differs
	// from ID: a route names the extension, not one of its devices.
	RouteTarget string
}

type DialplanRule struct {
	ID        string `json:"id"`
	Context   string `json:"context"`
	Extension string `json:"extension"`
	Priority  int    `json:"priority"`
	App       string `json:"app"`
	AppData   string `json:"appData"`
}

type Projector struct {
	db             *sql.DB
	tenantContexts bool
}

// New is optional for local UI development. When configured, all five
// connection values must be present; config.Load enforces that requirement.
func New(cfg config.Config) (*Projector, error) {
	dbCfg := cfg.AsteriskRealtimeDatabase
	if dbCfg.Host == "" {
		return nil, nil
	}
	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(dbCfg.User, dbCfg.Password),
		Host:   net.JoinHostPort(dbCfg.Host, strconv.Itoa(dbCfg.Port)),
		Path:   dbCfg.Name,
	}
	q := url.Values{}
	q.Set("sslmode", dbCfg.SSLMode)
	q.Set("connect_timeout", "3")
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	return &Projector{db: db, tenantContexts: cfg.AsteriskRealtime.TenantContexts}, nil
}

func (p *Projector) Close() error {
	if p == nil || p.db == nil {
		return nil
	}
	return p.db.Close()
}

func (p *Projector) Ready() bool { return p != nil && p.db != nil }

func (p *Projector) Ping(ctx context.Context) error {
	if !p.Ready() {
		return sql.ErrConnDone
	}
	if err := p.db.PingContext(ctx); err != nil {
		return err
	}
	return p.ValidateSchema(ctx)
}

// ValidateSchema checks the Asterisk Realtime tables, columns, and write
// privileges EchoPBX uses before reporting the integration as ready. It only
// reads metadata and zero rows; no Asterisk configuration is changed.
func (p *Projector) ValidateSchema(ctx context.Context) error {
	if !p.Ready() {
		return sql.ErrConnDone
	}
	const query = `SELECT
		(SELECT count(*) FROM (SELECT id, max_contacts, remove_existing FROM ps_aors LIMIT 0) AS aor_schema),
		(SELECT count(*) FROM (SELECT id, auth_type, username, password FROM ps_auths LIMIT 0) AS auth_schema),
		(SELECT count(*) FROM (SELECT id, transport, aors, auth, context, disallow, allow, direct_media, webrtc, dtls_auto_generate_cert, set_var, rtp_symmetric, force_rport, rewrite_contact FROM ps_endpoints LIMIT 0) AS endpoint_schema),
		(SELECT count(*) FROM (SELECT id, context, exten, priority, app, appdata FROM extensions LIMIT 0) AS dialplan_schema),
		has_table_privilege(current_user, 'ps_aors', 'SELECT') AND has_table_privilege(current_user, 'ps_aors', 'INSERT') AND has_table_privilege(current_user, 'ps_aors', 'UPDATE') AND has_table_privilege(current_user, 'ps_aors', 'DELETE'),
		has_table_privilege(current_user, 'ps_auths', 'SELECT') AND has_table_privilege(current_user, 'ps_auths', 'INSERT') AND has_table_privilege(current_user, 'ps_auths', 'UPDATE') AND has_table_privilege(current_user, 'ps_auths', 'DELETE'),
		has_table_privilege(current_user, 'ps_endpoints', 'SELECT') AND has_table_privilege(current_user, 'ps_endpoints', 'INSERT') AND has_table_privilege(current_user, 'ps_endpoints', 'UPDATE') AND has_table_privilege(current_user, 'ps_endpoints', 'DELETE'),
		has_table_privilege(current_user, 'extensions', 'SELECT') AND has_table_privilege(current_user, 'extensions', 'INSERT') AND has_table_privilege(current_user, 'extensions', 'UPDATE') AND has_table_privilege(current_user, 'extensions', 'DELETE'),
		has_sequence_privilege(current_user, 'extensions_id_seq', 'USAGE')`
	var aors, auths, endpoints, dialplan int
	var aorWritable, authWritable, endpointWritable, dialplanWritable, extensionIDSequenceUsable bool
	if err := p.db.QueryRowContext(ctx, query).Scan(
		&aors, &auths, &endpoints, &dialplan,
		&aorWritable, &authWritable, &endpointWritable, &dialplanWritable, &extensionIDSequenceUsable,
	); err != nil {
		return fmt.Errorf("validate Asterisk Realtime schema: %w", err)
	}
	for _, check := range []struct {
		table string
		ok    bool
	}{{"ps_aors", aorWritable}, {"ps_auths", authWritable}, {"ps_endpoints", endpointWritable}, {"extensions", dialplanWritable}} {
		if !check.ok {
			return fmt.Errorf("configured Asterisk Realtime role needs SELECT, INSERT, UPDATE, and DELETE on %s", check.table)
		}
	}
	if !extensionIDSequenceUsable {
		return errors.New("Asterisk Realtime role needs USAGE on sequence extensions_id_seq")
	}
	if p.tenantContexts {
		return p.validateContextsSchema(ctx)
	}
	return nil
}

func (p *Projector) ListDialplan(ctx context.Context) ([]DialplanRule, error) {
	if !p.Ready() {
		return nil, sql.ErrConnDone
	}
	rows, err := p.db.QueryContext(ctx, `SELECT id::text,context,exten,priority,app,appdata FROM extensions WHERE context LIKE 'echopbx-%' ORDER BY context,exten,priority`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	rules := make([]DialplanRule, 0)
	for rows.Next() {
		var rule DialplanRule
		if err := rows.Scan(&rule.ID, &rule.Context, &rule.Extension, &rule.Priority, &rule.App, &rule.AppData); err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	return rules, rows.Err()
}

type DialplanPriority struct {
	Priority int
	App      string
	AppData  string
}

var publishedApp = map[string]struct{}{
	"Answer": {}, "Dial": {}, "Playback": {}, "Wait": {}, "Hangup": {}, "Goto": {}, "NoOp": {},
}
var publishedAppData = regexp.MustCompile(`^[A-Za-z0-9_./,@'+*#& -]{0,120}$`)

// ReplaceDialplan replaces every priority for one EchoPBX-owned number.
// An empty list removes the route. Applications outside the editor's set are refused.
func (p *Projector) ReplaceDialplan(ctx context.Context, contextName, extension string, priorities []DialplanPriority) error {
	if !p.Ready() {
		return sql.ErrConnDone
	}
	if !strings.HasPrefix(contextName, "echopbx-") || extension == "" || strings.ContainsAny(contextName+extension, " \t\r\n;") {
		return errors.New("refusing to write a dialplan outside an EchoPBX route")
	}
	for i, priority := range priorities {
		if priority.Priority != i+1 {
			return errors.New("dialplan priorities must be continuous from 1")
		}
		// & joins Dial targets; nothing else EchoPBX publishes needs it.
		if _, ok := publishedApp[priority.App]; !ok || !publishedAppData.MatchString(priority.AppData) || (priority.App != "Dial" && strings.Contains(priority.AppData, "&")) {
			return errors.New("refusing to publish an unsupported dialplan application")
		}
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM extensions WHERE context=$1 AND exten=$2`, contextName, extension); err != nil {
		return err
	}
	for _, priority := range priorities {
		if _, err = tx.ExecContext(ctx, `INSERT INTO extensions (context, exten, priority, app, appdata) VALUES ($1,$2,$3,$4,$5)`, contextName, extension, priority.Priority, priority.App, priority.AppData); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (p *Projector) DeleteDialplan(ctx context.Context, contextName, extension string) error {
	return p.ReplaceDialplan(ctx, contextName, extension, nil)
}

// ProvisionEndpoint upserts the endpoint, AOR, and inbound auth as a single
// transaction. Boolean-like Asterisk Realtime enum values are sent as the
// string values used by Asterisk's generated schema ("yes"/"no"). The WSS
// transport itself is intentionally static Asterisk configuration.
func (p *Projector) ProvisionEndpoint(ctx context.Context, endpoint Endpoint) error {
	if !p.Ready() {
		return sql.ErrConnDone
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockEndpoint(ctx, tx, endpoint.ID); err != nil {
		return err
	}
	const managedMarker = "ECHOPBX_MANAGED=yes"
	var marker sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT set_var FROM ps_endpoints WHERE id=$1 FOR UPDATE`, endpoint.ID).Scan(&marker)
	endpointExists := err == nil
	if err == nil && (!marker.Valid || marker.String != managedMarker) {
		return errors.New("PJSIP endpoint id is already owned by another configuration")
	}
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == sql.ErrNoRows {
		for _, table := range []string{"ps_auths", "ps_aors"} {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id=$1)`, endpoint.ID).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return errors.New("PJSIP endpoint id collides with an unmanaged authentication or AOR object")
			}
		}
	}

	var result sql.Result
	if endpointExists {
		result, err = tx.ExecContext(ctx, `
			INSERT INTO ps_aors (id, max_contacts, remove_existing)
			VALUES ($1, 1, 'yes')
			ON CONFLICT (id) DO UPDATE SET max_contacts=EXCLUDED.max_contacts, remove_existing=EXCLUDED.remove_existing`, endpoint.ID)
	} else {
		result, err = tx.ExecContext(ctx, `INSERT INTO ps_aors (id, max_contacts, remove_existing) VALUES ($1, 1, 'yes')`, endpoint.ID)
	}
	if err != nil {
		return err
	}
	if err = ensureSingleRow(result); err != nil {
		return err
	}
	if endpointExists {
		result, err = tx.ExecContext(ctx, `
			INSERT INTO ps_auths (id, auth_type, username, password)
			VALUES ($1, 'userpass', $2, $3)
			ON CONFLICT (id) DO UPDATE SET auth_type=EXCLUDED.auth_type, username=EXCLUDED.username, password=EXCLUDED.password`, endpoint.ID, endpoint.Username, endpoint.Password)
	} else {
		result, err = tx.ExecContext(ctx, `INSERT INTO ps_auths (id, auth_type, username, password) VALUES ($1, 'userpass', $2, $3)`, endpoint.ID, endpoint.Username, endpoint.Password)
	}
	if err != nil {
		return err
	}
	if err = ensureSingleRow(result); err != nil {
		return err
	}
	const endpointColumns = `(id, transport, aors, auth, context, disallow, allow, direct_media, webrtc, dtls_auto_generate_cert, set_var`
	// Keep EchoPBX WebRTC endpoints on G.711 for interoperability with common
	// SIP phones/trunks. Asterisk can pass Opus through but this deployment has
	// no Opus<->G.711 transcoder, so an Opus-only negotiation drops the bridge.
	columns := endpointColumns + `)`
	values := `VALUES ($1, $2, $1, $1, $3, 'all', 'alaw,ulaw', 'no', 'yes', 'yes', $4)`
	update := `transport=EXCLUDED.transport, aors=EXCLUDED.aors, auth=EXCLUDED.auth,
				context=EXCLUDED.context, disallow=EXCLUDED.disallow, allow=EXCLUDED.allow,
				direct_media=EXCLUDED.direct_media, webrtc=EXCLUDED.webrtc,
				dtls_auto_generate_cert=EXCLUDED.dtls_auto_generate_cert, set_var=EXCLUDED.set_var`
	if endpoint.External {
		// A plain phone, usually behind NAT: answer to where its packets come from.
		columns = endpointColumns + `, rtp_symmetric, force_rport, rewrite_contact)`
		values = `VALUES ($1, $2, $1, $1, $3, 'all', 'alaw,ulaw', 'no', 'no', 'no', $4, 'yes', 'yes', 'yes')`
		update += `, rtp_symmetric=EXCLUDED.rtp_symmetric, force_rport=EXCLUDED.force_rport, rewrite_contact=EXCLUDED.rewrite_contact`
	}
	statement := `INSERT INTO ps_endpoints ` + columns + ` ` + values
	if endpointExists {
		statement += ` ON CONFLICT (id) DO UPDATE SET ` + update + ` WHERE ps_endpoints.set_var=EXCLUDED.set_var`
	}
	result, err = tx.ExecContext(ctx, statement, endpoint.ID, endpoint.Transport, endpoint.Context, managedMarker)
	if err != nil {
		return err
	}
	if err = ensureSingleRow(result); err != nil {
		return err
	}
	if !endpoint.SkipDialplan {
		if err = ensureDialplanRoute(ctx, tx, endpoint); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ensureDialplanRoute only creates a route in an empty EchoPBX context slot or
// accepts the exact route EchoPBX previously created. Never delete or replace
// an unrelated Realtime dialplan row while provisioning a phone endpoint.
func ensureDialplanRoute(ctx context.Context, tx *sql.Tx, endpoint Endpoint) error {
	rows, err := tx.QueryContext(ctx, `SELECT priority, app, appdata FROM extensions WHERE context=$1 AND exten=$2 ORDER BY priority FOR UPDATE`, endpoint.Context, endpoint.Extension)
	if err != nil {
		return err
	}
	target := endpoint.RouteTarget
	if target == "" {
		target = endpoint.ID
	}
	var priorities int
	var routeMatches bool
	for rows.Next() {
		var priority int
		var app, appData string
		if err := rows.Scan(&priority, &app, &appData); err != nil {
			_ = rows.Close()
			return err
		}
		priorities++
		if priority == 1 && app == "Dial" && appData == "PJSIP/"+target {
			routeMatches = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if priorities > 0 {
		if priorities == 1 && routeMatches {
			return nil
		}
		return errors.New("dialplan extension is already owned by another configuration")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO extensions (context, exten, priority, app, appdata) VALUES ($1, $2, 1, 'Dial', $3)`, endpoint.Context, endpoint.Extension, "PJSIP/"+target)
	return err
}

// RemoveEndpoint deletes the three EchoPBX-owned PJSIP objects and the routes
// that ring only them. Do not use shared IDs for unmanaged Asterisk objects.
func (p *Projector) RemoveEndpoint(ctx context.Context, endpointID string) error {
	return p.removeEndpoint(ctx, endpointID, true)
}

// RemoveDevice deletes the PJSIP objects of a switched-off device and leaves the
// dialplan, which the caller publishes again.
func (p *Projector) RemoveDevice(ctx context.Context, endpointID string) error {
	return p.removeEndpoint(ctx, endpointID, false)
}

func (p *Projector) removeEndpoint(ctx context.Context, endpointID string, withRoutes bool) error {
	if !p.Ready() {
		return sql.ErrConnDone
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockEndpoint(ctx, tx, endpointID); err != nil {
		return err
	}
	var marker sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT set_var FROM ps_endpoints WHERE id=$1 FOR UPDATE`, endpointID).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return tx.Commit()
	}
	if err != nil {
		return err
	}
	if !marker.Valid || marker.String != "ECHOPBX_MANAGED=yes" {
		return errors.New("refusing to remove a PJSIP endpoint not managed by EchoPBX")
	}
	if err := deleteContacts(ctx, tx, endpointID); err != nil {
		return err
	}
	for _, table := range []string{"ps_endpoints", "ps_auths", "ps_aors"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE id=$1`, endpointID); err != nil {
			return err
		}
	}
	if !withRoutes {
		return tx.Commit()
	}
	dialTarget := "PJSIP/" + endpointID
	if _, err := tx.ExecContext(ctx, `DELETE FROM extensions WHERE left(context,8)='echopbx-' AND (appdata=$1 OR left(appdata, char_length($1)+1)=$1 || ',')`, dialTarget); err != nil {
		return err
	}
	return tx.Commit()
}

// RevokeEndpoint replaces a managed endpoint's password and drops its
// registrations. An endpoint that is not EchoPBX's holds no EchoPBX credential.
func (p *Projector) RevokeEndpoint(ctx context.Context, endpointID, password string) error {
	if !p.Ready() {
		return sql.ErrConnDone
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockEndpoint(ctx, tx, endpointID); err != nil {
		return err
	}
	var marker sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT set_var FROM ps_endpoints WHERE id=$1 FOR UPDATE`, endpointID).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && marker.String != "ECHOPBX_MANAGED=yes") {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE ps_auths SET password=$2 WHERE id=$1`, endpointID, password); err != nil {
		return err
	}
	if err = deleteContacts(ctx, tx, endpointID); err != nil {
		return err
	}
	return tx.Commit()
}

// deleteContacts drops registrations. Installations that keep them outside
// Realtime have no ps_contacts table, and a failed statement would otherwise
// abort the transaction.
func deleteContacts(ctx context.Context, tx *sql.Tx, endpointID string) error {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT contacts`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM ps_contacts WHERE endpoint=$1`, endpointID)
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "42P01" {
		_, err = tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT contacts`)
	}
	return err
}

func lockEndpoint(ctx context.Context, tx *sql.Tx, endpointID string) error {
	var locked bool
	return tx.QueryRowContext(ctx, `SELECT true FROM (SELECT pg_advisory_xact_lock(hashtextextended($1, 0))) AS advisory_lock`, "echopbx-pjsip:"+endpointID).Scan(&locked)
}

func ensureSingleRow(result sql.Result) error {
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return errors.New("Asterisk Realtime object changed ownership during provisioning")
	}
	return nil
}

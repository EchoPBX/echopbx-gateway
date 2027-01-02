package asteriskrealtime

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
)

type fakeState struct {
	mu              sync.Mutex
	queries         []string
	args            [][]driver.NamedValue
	marker          *string
	schemaErr       error
	execErrorOn     string
	zeroRowsOn      string
	permissionErrOn string
	dialplanRows    []fakeDialplanRoute
	commits         int
	rollbacks       int
}

type fakeDialplanRoute struct {
	priority int64
	app      string
	appData  string
}

type fakeDriver struct{ state *fakeState }
type fakeConn struct{ state *fakeState }
type fakeTx struct{ state *fakeState }
type fakeRows struct {
	columns []string
	values  [][]driver.Value
	index   int
}

var testDriverID atomic.Uint64

func (d fakeDriver) Open(string) (driver.Conn, error)                           { return fakeConn{state: d.state}, nil }
func (c fakeConn) Prepare(string) (driver.Stmt, error)                          { return nil, errors.New("not implemented") }
func (c fakeConn) Close() error                                                 { return nil }
func (c fakeConn) Begin() (driver.Tx, error)                                    { return fakeTx{state: c.state}, nil }
func (c fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) { return c.Begin() }
func (t fakeTx) Commit() error                                                  { t.state.commits++; return nil }
func (t fakeTx) Rollback() error                                                { t.state.rollbacks++; return nil }
func (c fakeConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	c.state.queries = append(c.state.queries, query)
	c.state.args = append(c.state.args, args)
	if c.state.execErrorOn != "" && strings.Contains(query, c.state.execErrorOn) {
		return nil, errors.New("injected realtime write failure")
	}
	if c.state.zeroRowsOn != "" && strings.Contains(query, c.state.zeroRowsOn) {
		return driver.RowsAffected(0), nil
	}
	return driver.RowsAffected(1), nil
}
func (c fakeConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	c.state.queries = append(c.state.queries, query)
	if strings.Contains(query, "endpoint_schema") && c.state.schemaErr != nil {
		return nil, c.state.schemaErr
	}
	if strings.Contains(query, "aor_schema") {
		aorWritable := c.state.permissionErrOn != "ps_aors"
		authWritable := c.state.permissionErrOn != "ps_auths"
		endpointWritable := c.state.permissionErrOn != "ps_endpoints"
		dialplanWritable := c.state.permissionErrOn != "extensions"
		sequenceUsable := c.state.permissionErrOn != "sequence"
		return &fakeRows{
			columns: []string{"aors", "auths", "endpoints", "dialplan", "aor_writable", "auth_writable", "endpoint_writable", "dialplan_writable", "sequence_usable"},
			values:  [][]driver.Value{{int64(0), int64(0), int64(0), int64(0), aorWritable, authWritable, endpointWritable, dialplanWritable, sequenceUsable}},
		}, nil
	}
	if strings.Contains(query, "SELECT set_var FROM ps_endpoints") {
		if c.state.marker == nil {
			return &fakeRows{columns: []string{"set_var"}}, nil
		}
		return &fakeRows{columns: []string{"set_var"}, values: [][]driver.Value{{*c.state.marker}}}, nil
	}
	if strings.Contains(query, "SELECT priority, app, appdata FROM extensions") {
		values := make([][]driver.Value, 0, len(c.state.dialplanRows))
		for _, route := range c.state.dialplanRows {
			values = append(values, []driver.Value{route.priority, route.app, route.appData})
		}
		return &fakeRows{columns: []string{"priority", "app", "appdata"}, values: values}, nil
	}
	return &fakeRows{columns: []string{"exists"}, values: [][]driver.Value{{false}}}, nil
}

func TestPingValidatesTheAsteriskRealtimeSchemaWithoutWriting(t *testing.T) {
	state := &fakeState{}
	p := newTestProjector(t, state)
	if err := p.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(state.queries) != 1 {
		t.Fatalf("schema checks=%d; want 1 combined read-only check", len(state.queries))
	}
	for _, query := range state.queries {
		if !strings.Contains(query, "LIMIT 0") {
			t.Errorf("health check should be read-only, got %q", query)
		}
		for _, required := range []string{"ps_aors", "ps_auths", "ps_endpoints", "extensions", "webrtc", "dtls_auto_generate_cert", "set_var", "has_table_privilege", "has_sequence_privilege"} {
			if !strings.Contains(query, required) {
				t.Errorf("schema check is missing %q", required)
			}
		}
	}
}

func TestPingReportsMissingAsteriskRealtimeColumns(t *testing.T) {
	state := &fakeState{schemaErr: errors.New(`column "set_var" does not exist`)}
	p := newTestProjector(t, state)
	err := p.Ping(context.Background())
	if err == nil || !strings.Contains(err.Error(), "validate Asterisk Realtime schema") || !strings.Contains(err.Error(), "set_var") {
		t.Fatalf("schema validation error=%v", err)
	}
}

func TestPingReportsMissingAsteriskRealtimeWriterGrants(t *testing.T) {
	state := &fakeState{permissionErrOn: "ps_auths"}
	p := newTestProjector(t, state)
	err := p.Ping(context.Background())
	if err == nil || !strings.Contains(err.Error(), "needs SELECT, INSERT, UPDATE, and DELETE on ps_auths") {
		t.Fatalf("missing grant error=%v", err)
	}
}

func TestPingReportsMissingExtensionSequenceUsage(t *testing.T) {
	state := &fakeState{permissionErrOn: "sequence"}
	p := newTestProjector(t, state)
	err := p.Ping(context.Background())
	if err == nil || !strings.Contains(err.Error(), "USAGE on sequence extensions_id_seq") {
		t.Fatalf("missing sequence usage error=%v", err)
	}
}
func (r *fakeRows) Columns() []string { return r.columns }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.index >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.index])
	r.index++
	return nil
}

func newTestProjector(t *testing.T, state *fakeState) *Projector {
	t.Helper()
	name := fmt.Sprintf("echopbx-realtime-test-%d", testDriverID.Add(1))
	sql.Register(name, fakeDriver{state: state})
	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &Projector{db: db}
}

func TestProvisionEndpointProjectsWebRTCObjectsAndInternalRouteTransactionally(t *testing.T) {
	state := &fakeState{}
	p := newTestProjector(t, state)
	err := p.ProvisionEndpoint(context.Background(), Endpoint{
		ID: "echopbx_1001", Extension: "1001", Username: "echopbx_1001", Password: "test-secret",
		Transport: "transport-wss", Context: "echopbx-internal",
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.commits != 1 || state.rollbacks != 0 {
		t.Fatalf("tx commits=%d rollbacks=%d", state.commits, state.rollbacks)
	}
	if len(state.args) != 4 {
		t.Fatalf("executed %d projection statements; want 4", len(state.args))
	}
	joined := strings.Join(state.queries, "\n")
	for _, want := range []string{"pg_advisory_xact_lock", "INSERT INTO ps_aors", "INSERT INTO ps_auths", "INSERT INTO ps_endpoints", "dtls_auto_generate_cert", "'alaw,ulaw'", "SELECT priority, app, appdata FROM extensions", "INSERT INTO extensions"} {
		if !strings.Contains(joined, want) {
			t.Errorf("projection did not execute %q", want)
		}
	}
	if strings.Contains(joined, "DELETE FROM extensions") {
		t.Fatal("endpoint provisioning must not delete existing dialplan rules")
	}
	if got := state.args[len(state.args)-1]; len(got) != 3 || got[0].Value != "echopbx-internal" || got[1].Value != "1001" || got[2].Value != "PJSIP/echopbx_1001" {
		t.Fatalf("internal route args=%v; want context, extension, and endpoint URI", got)
	}
	for _, query := range state.queries {
		if strings.Contains(query, "INSERT INTO ps_aors") || strings.Contains(query, "INSERT INTO ps_auths") || strings.Contains(query, "INSERT INTO ps_endpoints") {
			if strings.Contains(query, "ON CONFLICT") {
				t.Errorf("new endpoint path must not overwrite an unmanaged realtime object: %q", query)
			}
		}
	}
	markerFound := false
	for _, args := range state.args {
		for _, arg := range args {
			if arg.Value == "ECHOPBX_MANAGED=yes" {
				markerFound = true
			}
		}
	}
	if !markerFound {
		t.Fatal("endpoint ownership marker is missing")
	}
}

func TestProvisionEndpointAcceptsItsExistingInternalRouteWithoutReplacingIt(t *testing.T) {
	state := &fakeState{dialplanRows: []fakeDialplanRoute{{priority: 1, app: "Dial", appData: "PJSIP/echopbx_1001"}}}
	p := newTestProjector(t, state)
	if err := p.ProvisionEndpoint(context.Background(), Endpoint{
		ID: "echopbx_1001", Extension: "1001", Username: "echopbx_1001", Password: "test-secret",
		Transport: "transport-wss", Context: "echopbx-internal",
	}); err != nil {
		t.Fatal(err)
	}
	for _, query := range state.queries {
		if strings.Contains(query, "INSERT INTO extensions") {
			t.Fatal("matching managed route should not be inserted again")
		}
	}
	if state.commits != 1 || state.rollbacks != 0 {
		t.Fatalf("matching route commits=%d rollbacks=%d; want 1 and 0", state.commits, state.rollbacks)
	}
}

func TestProvisionEndpointDoesNotOverwriteAnUnmanagedDialplanRoute(t *testing.T) {
	state := &fakeState{dialplanRows: []fakeDialplanRoute{{priority: 1, app: "Dial", appData: "PJSIP/customer-owned"}}}
	p := newTestProjector(t, state)
	err := p.ProvisionEndpoint(context.Background(), Endpoint{
		ID: "echopbx_1001", Extension: "1001", Username: "echopbx_1001", Password: "test-secret",
		Transport: "transport-wss", Context: "echopbx-internal",
	})
	if err == nil || !strings.Contains(err.Error(), "dialplan extension is already owned") {
		t.Fatalf("unmanaged dialplan collision error=%v", err)
	}
	for _, query := range state.queries {
		if strings.Contains(query, "INSERT INTO extensions") || strings.Contains(query, "DELETE FROM extensions") {
			t.Fatalf("unmanaged dialplan route was modified: %q", query)
		}
	}
	if state.commits != 0 || state.rollbacks != 1 {
		t.Fatalf("collision commits=%d rollbacks=%d; want 0 and 1", state.commits, state.rollbacks)
	}
}

func TestProvisionEndpointUpdatesOnlyExistingMarkedEndpoint(t *testing.T) {
	marker := "ECHOPBX_MANAGED=yes"
	state := &fakeState{marker: &marker}
	p := newTestProjector(t, state)
	err := p.ProvisionEndpoint(context.Background(), Endpoint{
		ID: "echopbx_1001", Extension: "1001", Username: "echopbx_1001", Password: "test-secret",
		Transport: "transport-wss", Context: "echopbx-internal",
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(state.queries, "\n")
	for _, want := range []string{"INSERT INTO ps_aors", "INSERT INTO ps_auths", "INSERT INTO ps_endpoints", "ON CONFLICT"} {
		if !strings.Contains(joined, want) {
			t.Errorf("managed endpoint update did not include %q", want)
		}
	}
	if state.commits != 1 {
		t.Fatalf("managed endpoint update commits=%d; want 1", state.commits)
	}
}

func TestProvisionEndpointRollsBackWhenARealtimeWriteFails(t *testing.T) {
	state := &fakeState{execErrorOn: "INSERT INTO ps_auths"}
	p := newTestProjector(t, state)
	err := p.ProvisionEndpoint(context.Background(), Endpoint{
		ID: "echopbx_1001", Extension: "1001", Username: "echopbx_1001", Password: "test-secret",
		Transport: "transport-wss", Context: "echopbx-internal",
	})
	if err == nil {
		t.Fatal("injected write failure should fail provisioning")
	}
	if state.commits != 0 || state.rollbacks != 1 {
		t.Fatalf("failed projection commits=%d rollbacks=%d; want 0 and 1", state.commits, state.rollbacks)
	}
}

func TestProvisionEndpointRejectsZeroRowOwnershipUpdate(t *testing.T) {
	marker := "ECHOPBX_MANAGED=yes"
	state := &fakeState{marker: &marker, zeroRowsOn: "INSERT INTO ps_endpoints"}
	p := newTestProjector(t, state)
	err := p.ProvisionEndpoint(context.Background(), Endpoint{
		ID: "echopbx_1001", Extension: "1001", Username: "echopbx_1001", Password: "test-secret",
		Transport: "transport-wss", Context: "echopbx-internal",
	})
	if err == nil || !strings.Contains(err.Error(), "changed ownership") {
		t.Fatalf("zero-row endpoint update error=%v", err)
	}
	if state.commits != 0 || state.rollbacks != 1 {
		t.Fatalf("zero-row update commits=%d rollbacks=%d; want 0 and 1", state.commits, state.rollbacks)
	}
	if strings.Contains(strings.Join(state.queries, "\n"), "DELETE FROM extensions") {
		t.Fatal("dialplan route was modified after endpoint ownership update failed")
	}
}

func TestProvisionEndpointRefusesUnmanagedEndpointCollision(t *testing.T) {
	marker := "MANAGED_BY_SOMEBODY_ELSE"
	state := &fakeState{marker: &marker}
	p := newTestProjector(t, state)
	err := p.ProvisionEndpoint(context.Background(), Endpoint{ID: "echopbx_1001", Extension: "1001", Username: "echopbx_1001", Password: "secret", Transport: "transport-wss", Context: "echopbx-internal"})
	if err == nil || !strings.Contains(err.Error(), "already owned") {
		t.Fatalf("collision error=%v", err)
	}
	if state.commits != 0 {
		t.Fatal("collision transaction must not commit")
	}
	if len(state.args) != 0 {
		t.Fatalf("collision wrote %d rows before refusing", len(state.args))
	}
}

func TestProvisionEndpointCanLeaveAnExistingDialplanUntouched(t *testing.T) {
	state := &fakeState{dialplanRows: []fakeDialplanRoute{{priority: 1, app: "Playback", appData: "hello-world"}}}
	p := newTestProjector(t, state)
	err := p.ProvisionEndpoint(context.Background(), Endpoint{
		ID: "echopbx_1001", Extension: "1001", Username: "echopbx_1001", Password: "test-secret",
		Transport: "transport-wss", Context: "echopbx-internal", SkipDialplan: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(state.queries, "\n")
	if strings.Contains(joined, "FROM extensions") || strings.Contains(joined, "INSERT INTO extensions") {
		t.Fatal("SkipDialplan still touched the dialplan")
	}
	if state.commits != 1 {
		t.Fatalf("commits=%d", state.commits)
	}
}

func TestReplaceDialplanWritesOnlySupportedApplications(t *testing.T) {
	state := &fakeState{}
	p := newTestProjector(t, state)
	err := p.ReplaceDialplan(context.Background(), "echopbx-internal", "1001", []DialplanPriority{{Priority: 1, App: "System", AppData: "echo"}})
	if err == nil || state.commits != 0 || len(state.queries) != 0 {
		t.Fatalf("unsafe publish err=%v commits=%d queries=%d", err, state.commits, len(state.queries))
	}
	err = p.ReplaceDialplan(context.Background(), "echopbx-internal", "1001", []DialplanPriority{
		{Priority: 1, App: "Answer"},
		{Priority: 2, App: "Dial", AppData: "PJSIP/echopbx_1001"},
		{Priority: 3, App: "Hangup"},
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(state.queries, "\n")
	if !strings.Contains(joined, "DELETE FROM extensions") || strings.Count(joined, "INSERT INTO extensions") != 3 || state.commits != 1 {
		t.Fatalf("publish queries=%s commits=%d", joined, state.commits)
	}
}

func lineDestination() []dialplan.Application {
	return []dialplan.Application{
		{Priority: 1, App: "Answer"},
		{Priority: 2, App: "Dial", AppData: "PJSIP/echopbx_2001&PJSIP/echopbx_2001_sip,20"},
		{Priority: 3, App: "Hangup"},
	}
}

func TestProvisionLineEndpoint(t *testing.T) {
	state := &fakeState{}
	p := newTestProjector(t, state)
	err := p.ProvisionEndpoint(context.Background(), Endpoint{
		ID: "echopbx_8000000001", Extension: "8000000001", Username: "8000000001", Password: "0123456789abcdef0123456789abcdef",
		Transport: "transport-udp", Context: "echopbx-t001-inbound", Line: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.commits != 1 || state.rollbacks != 0 {
		t.Fatalf("line tx commits=%d rollbacks=%d", state.commits, state.rollbacks)
	}
	joined := strings.Join(state.queries, "\n")
	for _, want := range []string{
		"INSERT INTO ps_aors", "INSERT INTO ps_auths", "INSERT INTO ps_endpoints",
		"'userpass'", "'username'", "'rfc4733'", "'alaw,ulaw'",
		"rtp_symmetric", "force_rport", "rewrite_contact", "identify_by", "allow_transfer", "allow_subscribe", "trust_id_inbound", "dtmf_mode",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("line projection did not include %q", want)
		}
	}
	if strings.Contains(joined, "FROM extensions") || strings.Contains(joined, "INSERT INTO extensions") || strings.Contains(joined, "DELETE FROM extensions") {
		t.Fatal("a line endpoint must never write a route")
	}
	var endpointQuery string
	for _, query := range state.queries {
		if strings.Contains(query, "INSERT INTO ps_endpoints") {
			endpointQuery = query
		}
	}
	for _, want := range []string{"'no', 'no', 'no', $4", "'yes', 'yes', 'yes', 'username', 'no', 'no', 'yes', 'rfc4733'"} {
		if !strings.Contains(endpointQuery, want) {
			t.Errorf("line endpoint values %q missing from %q", want, endpointQuery)
		}
	}
	found := false
	for _, args := range state.args {
		if len(args) == 4 && args[1].Value == "transport-udp" && args[2].Value == "echopbx-t001-inbound" && args[3].Value == "ECHOPBX_MANAGED=yes" {
			found = true
		}
	}
	if !found {
		t.Fatal("line endpoint was not written with the transport and its inbound context")
	}
}

func TestProvisionLineEndpointUpdatesItsOwnManagedObjects(t *testing.T) {
	marker := "ECHOPBX_MANAGED=yes"
	state := &fakeState{marker: &marker}
	p := newTestProjector(t, state)
	err := p.ProvisionEndpoint(context.Background(), Endpoint{
		ID: "echopbx_8000000001", Extension: "8000000001", Username: "8000000001", Password: "0123456789abcdef0123456789abcdef",
		Transport: "transport-udp", Context: "echopbx-t001-inbound", Line: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(state.queries, "\n"), "identify_by=EXCLUDED.identify_by") {
		t.Fatal("managed line update does not refresh its endpoint options")
	}
}

func TestReplaceGeneratedWritesAndRemoves(t *testing.T) {
	inbound, err := dialplan.InboundApps(lineA, lineDestination())
	if err != nil {
		t.Fatal(err)
	}
	outbound, err := dialplan.OutboundApps([]string{lineA}, []string{"echopbx_2001"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, context, extension string
		apps                     []dialplan.Application
	}{
		{"inbound", "echopbx-t001-inbound", lineA, inbound},
		{"outbound", "echopbx-internal", dialplan.OutboundExtension, outbound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &fakeState{}
			p := newTestProjector(t, state)
			if err := p.ReplaceGenerated(context.Background(), tc.context, tc.extension, tc.apps); err != nil {
				t.Fatal(err)
			}
			if state.commits != 1 {
				t.Fatalf("commits=%d", state.commits)
			}
			inserts := 0
			for _, query := range state.queries {
				if strings.Contains(query, "INSERT INTO extensions") {
					inserts++
				}
			}
			if inserts != len(tc.apps) {
				t.Fatalf("inserted %d rows; want %d", inserts, len(tc.apps))
			}
			removal := newTestProjector(t, &fakeState{dialplanRows: []fakeDialplanRoute{{priority: 1, app: "Set", appData: "GROUP(echopbx-line)=" + lineA}}})
			if err := removal.ReplaceGenerated(context.Background(), tc.context, tc.extension, nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReplaceGeneratedRemovesOnlyItsOwnRows(t *testing.T) {
	state := &fakeState{dialplanRows: []fakeDialplanRoute{{priority: 1, app: "Set", appData: "GROUP(echopbx-line)=" + lineA}, {priority: 2, app: "Hangup"}}}
	p := newTestProjector(t, state)
	if err := p.ReplaceGenerated(context.Background(), "echopbx-t001-inbound", lineA, nil); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(state.queries, "\n")
	if !strings.Contains(joined, "DELETE FROM extensions") || strings.Contains(joined, "INSERT INTO extensions") || state.commits != 1 {
		t.Fatalf("removal queries=%s commits=%d", joined, state.commits)
	}
}

func TestReplaceGeneratedKeepsForeignRows(t *testing.T) {
	foreign := []fakeDialplanRoute{{priority: 1, app: "Dial", appData: "PJSIP/customer-owned"}}
	inbound, err := dialplan.InboundApps(lineA, lineDestination())
	if err != nil {
		t.Fatal(err)
	}

	state := &fakeState{dialplanRows: foreign}
	p := newTestProjector(t, state)
	err = p.ReplaceGenerated(context.Background(), "echopbx-t001-inbound", lineA, inbound)
	if err == nil || !strings.Contains(err.Error(), "already owned") {
		t.Fatalf("foreign write error=%v", err)
	}
	if state.commits != 0 || state.rollbacks != 1 {
		t.Fatalf("foreign write commits=%d rollbacks=%d; want 0 and 1", state.commits, state.rollbacks)
	}
	for _, query := range state.queries {
		if strings.Contains(query, "DELETE FROM extensions") || strings.Contains(query, "INSERT INTO extensions") {
			t.Fatalf("foreign row was modified: %q", query)
		}
	}

	state = &fakeState{dialplanRows: foreign}
	p = newTestProjector(t, state)
	if err := p.ReplaceGenerated(context.Background(), "echopbx-t001-inbound", lineA, nil); err != nil {
		t.Fatalf("removal of a foreign route should be a no-op, got %v", err)
	}
	for _, query := range state.queries {
		if strings.Contains(query, "DELETE FROM extensions") {
			t.Fatalf("removal deleted a foreign route: %q", query)
		}
	}
}

func TestReplaceGeneratedRefusesOtherContextsAndForgedRows(t *testing.T) {
	inbound, err := dialplan.InboundApps(lineA, lineDestination())
	if err != nil {
		t.Fatal(err)
	}
	outbound, err := dialplan.OutboundApps([]string{lineA}, []string{"echopbx_2001"})
	if err != nil {
		t.Fatal(err)
	}
	forged := []dialplan.Application{{Priority: 1, App: "Set", AppData: "GROUP(echopbx-line)=" + lineA}, {Priority: 2, App: "Dial", AppData: "PJSIP/8000000002,30,i"}, {Priority: 3, App: "Hangup"}}
	cases := []struct {
		name, context, extension string
		apps                     []dialplan.Application
	}{
		{"inbound rows in the phone context", "echopbx-internal", lineA, inbound},
		{"inbound rows for a non-line", "echopbx-t001-inbound", "2001", inbound},
		{"outbound rows on a reserved pattern elsewhere", "echopbx-internal", "_9X.", outbound},
		{"outbound rows in a non-echopbx context", "internal", dialplan.OutboundExtension, outbound},
		{"hand-written rows dialling a trunk", "echopbx-t001-inbound", lineA, forged},
		{"outbound rows for a different line", "echopbx-internal", dialplan.OutboundExtension, []dialplan.Application{{Priority: 1, App: "Set", AppData: "ECHOPBX_N=${FILTER(0-9,${EXTEN:1})}"}, {Priority: 2, App: "Dial", AppData: "PJSIP/x@8000000002,60,i"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := &fakeState{}
			p := newTestProjector(t, state)
			if err := p.ReplaceGenerated(context.Background(), tc.context, tc.extension, tc.apps); err == nil {
				t.Fatal("expected refusal")
			}
			if len(state.queries) != 0 || state.commits != 0 {
				t.Fatalf("refused write touched the database: queries=%v commits=%d", state.queries, state.commits)
			}
		})
	}
}

const (
	lineA = "8000000001"
)

func TestProvisionEndpointWritesTheHoldMusicClass(t *testing.T) {
	state := &fakeState{}
	p := newTestProjector(t, state)
	err := p.ProvisionEndpoint(context.Background(), Endpoint{
		ID: "echopbx_1001", Extension: "1001", Username: "echopbx_1001", Password: "test-secret",
		Transport: "transport-wss", Context: "echopbx-internal", MohSuggest: "echopbx-t001-m3",
	})
	if err != nil {
		t.Fatal(err)
	}
	var endpointQuery string
	for _, query := range state.queries {
		if strings.Contains(query, "INSERT INTO ps_endpoints") {
			endpointQuery = query
		}
	}
	if !strings.Contains(endpointQuery, "moh_suggest") || !strings.Contains(endpointQuery, "NULLIF($5,'')") {
		t.Fatalf("endpoint insert does not write moh_suggest: %q", endpointQuery)
	}
	if endpointQuery == "" {
		t.Fatal("no INSERT INTO ps_endpoints was executed")
	}
	found := false
	for _, args := range state.args {
		if len(args) == 5 && args[0].Value == "echopbx_1001" && args[1].Value == "transport-wss" {
			found = found || args[4].Value == "echopbx-t001-m3"
		}
	}
	if !found {
		t.Fatal("endpoint was not written with the hold music class last")
	}
}

func TestProvisionEndpointUpdatesTheHoldMusicOfAManagedEndpoint(t *testing.T) {
	marker := "ECHOPBX_MANAGED=yes"
	state := &fakeState{marker: &marker}
	p := newTestProjector(t, state)
	err := p.ProvisionEndpoint(context.Background(), Endpoint{
		ID: "echopbx_1001", Extension: "1001", Username: "echopbx_1001", Password: "test-secret",
		Transport: "transport-wss", Context: "echopbx-internal",
	})
	if err != nil {
		t.Fatal(err)
	}
	inserts := 0
	for _, query := range state.queries {
		if strings.Contains(query, "INSERT INTO ps_endpoints") {
			inserts++
			if !strings.Contains(query, "moh_suggest=EXCLUDED.moh_suggest") {
				t.Fatalf("an existing endpoint is not updated with its hold music: %q", query)
			}
		}
	}
	if inserts != 1 {
		t.Fatalf("%d endpoint inserts executed; want 1", inserts)
	}
}

func TestProvisionLineEndpointNeverWritesHoldMusic(t *testing.T) {
	state := &fakeState{}
	p := newTestProjector(t, state)
	err := p.ProvisionEndpoint(context.Background(), Endpoint{
		ID: "echopbx_8000000001", Extension: "8000000001", Username: "8000000001", Password: "0123456789abcdef0123456789abcdef",
		Transport: "transport-udp", Context: "echopbx-t001-inbound", Line: true, MohSuggest: "echopbx-t001-m3",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range state.queries {
		if strings.Contains(query, "moh_suggest") {
			t.Fatalf("a line must never get hold music: %q", query)
		}
	}
}

func TestSetMohSuggestWritesOnlyManagedEndpoints(t *testing.T) {
	state := &fakeState{}
	p := newTestProjector(t, state)
	if err := p.SetMohSuggest(context.Background(), []string{"echopbx_2001", "echopbx_2001_sip"}, ""); err != nil {
		t.Fatal(err)
	}
	if state.commits != 1 || state.rollbacks != 0 {
		t.Fatalf("tx commits=%d rollbacks=%d", state.commits, state.rollbacks)
	}
	var updates int
	for _, query := range state.queries {
		if strings.Contains(query, "UPDATE ps_endpoints SET moh_suggest=NULLIF($2,'')") {
			updates++
			if !strings.Contains(query, "set_var='ECHOPBX_MANAGED=yes'") {
				t.Errorf("update is not limited to managed endpoints: %q", query)
			}
		}
	}
	if updates != 2 {
		t.Fatalf("%d updates; want one per endpoint", updates)
	}
	for _, args := range state.args {
		if len(args) == 2 && (args[0].Value == "echopbx_2001" || args[0].Value == "echopbx_2001_sip") && args[1].Value != "" {
			t.Errorf("args %v; an empty class clears the column", args)
		}
	}
}

func TestSetMohSuggestWithNoEndpointsWritesNothing(t *testing.T) {
	state := &fakeState{}
	p := newTestProjector(t, state)
	if err := p.SetMohSuggest(context.Background(), nil, "echopbx-t001-m3"); err != nil {
		t.Fatal(err)
	}
	if len(state.queries) != 0 {
		t.Fatalf("queries %v; want none", state.queries)
	}
}

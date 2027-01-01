package extensions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
)

// CallFlow is one tenant's flow. Key names its extensions in Asterisk.
type CallFlow struct {
	ID     string             `json:"id"`
	Key    int                `json:"-"`
	Name   string             `json:"name"`
	Number string             `json:"number"`
	Graph  dialplan.FlowGraph `json:"graph"`
}

const flowColumns = `id::text,key,name,number,graph`

func scanFlow(row interface{ Scan(...any) error }) (CallFlow, error) {
	var flow CallFlow
	var graph []byte
	if err := row.Scan(&flow.ID, &flow.Key, &flow.Name, &flow.Number, &graph); err != nil {
		return flow, err
	}
	return flow, json.Unmarshal(graph, &flow.Graph)
}

func (r *Repository) ListFlows(ctx context.Context, tenantID string) ([]CallFlow, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+flowColumns+` FROM call_flows WHERE tenant_id=$1::uuid ORDER BY number,id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]CallFlow, 0)
	for rows.Next() {
		flow, err := scanFlow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, flow)
	}
	return out, rows.Err()
}

func (r *Repository) GetFlow(ctx context.Context, tenantID, id string) (CallFlow, error) {
	return scanFlow(r.db.QueryRowContext(ctx, `SELECT `+flowColumns+` FROM call_flows WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, id))
}

// FlowByNumber finds the flow behind a number, if there is one.
func (r *Repository) FlowByNumber(ctx context.Context, tenantID, number string) (CallFlow, bool, error) {
	flow, err := scanFlow(r.db.QueryRowContext(ctx, `SELECT `+flowColumns+` FROM call_flows WHERE tenant_id=$1::uuid AND number=$2`, tenantID, number))
	if errors.Is(err, sql.ErrNoRows) {
		return flow, false, nil
	}
	return flow, err == nil, err
}

// SaveFlow creates the flow when it has no ID and replaces it otherwise.
func (r *Repository) SaveFlow(ctx context.Context, tenantID string, flow CallFlow) (CallFlow, error) {
	graph, err := json.Marshal(flow.Graph)
	if err != nil {
		return flow, err
	}
	if flow.ID == "" {
		return scanFlow(r.db.QueryRowContext(ctx, `INSERT INTO call_flows(tenant_id,name,number,graph) VALUES($1::uuid,$2,$3,$4) RETURNING `+flowColumns, tenantID, flow.Name, flow.Number, graph))
	}
	return scanFlow(r.db.QueryRowContext(ctx, `UPDATE call_flows SET name=$3,number=$4,graph=$5,updated_at=now() WHERE tenant_id=$1::uuid AND id=$2::uuid RETURNING `+flowColumns, tenantID, flow.ID, flow.Name, flow.Number, graph))
}

func (r *Repository) DeleteFlow(ctx context.Context, tenantID, id string) error {
	result, err := r.db.ExecContext(ctx, `DELETE FROM call_flows WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, id)
	if err != nil {
		return err
	}
	return requireRow(result)
}

// ExtensionDevices finds an extension by its number for a flow. One that does
// not exist has no endpoint.
func (r *Repository) ExtensionDevices(ctx context.Context, tenantID, number string) (endpoint string, softphone, external bool, err error) {
	err = r.db.QueryRowContext(ctx, `SELECT sip_endpoint_id,softphone_enabled,sip_enabled FROM extensions WHERE tenant_id=$1::uuid AND extension=$2 AND enabled=TRUE`, tenantID, number).Scan(&endpoint, &softphone, &external)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}
	return endpoint, softphone, external, err
}

// FlowByKey finds a tenant's flow by the key its Asterisk extensions carry.
func (r *Repository) FlowByKey(ctx context.Context, tenantNumber, key int) (CallFlow, error) {
	return scanFlow(r.db.QueryRowContext(ctx, `SELECT `+flowColumns+` FROM call_flows WHERE key=$2 AND tenant_id=(SELECT id FROM tenants WHERE number=$1)`, tenantNumber, key))
}

// FlowAnyTenant finds a flow by ID alone, with its tenant's number. It is for
// the queue runtime, whose IDs come from its own turns, never from a request.
func (r *Repository) FlowAnyTenant(ctx context.Context, id string) (CallFlow, int, error) {
	var flow CallFlow
	var graph []byte
	var tenantNumber int
	err := r.db.QueryRowContext(ctx, `SELECT f.id::text,f.key,f.name,f.number,f.graph,t.number FROM call_flows f JOIN tenants t ON t.id=f.tenant_id WHERE f.id=$1::uuid`, id).
		Scan(&flow.ID, &flow.Key, &flow.Name, &flow.Number, &graph, &tenantNumber)
	if err != nil {
		return flow, 0, noRowsForBadID(err)
	}
	return flow, tenantNumber, json.Unmarshal(graph, &flow.Graph)
}

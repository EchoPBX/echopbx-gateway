package extensions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// MaxGatewayPorts is the most ports a gateway may have.
const MaxGatewayPorts = 32

// Gateway is one analog PSTN gateway; its lines are sip_trunks rows. Model is
// "gxw4108", which has its own setup help, or "other".
type Gateway struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Model string `json:"model"`
	Ports int    `json:"ports"`
}

func (r *Repository) ListGateways(ctx context.Context, tenantID string) ([]Gateway, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id::text,name,model,port_count FROM gateways WHERE tenant_id=$1::uuid ORDER BY name,id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Gateway, 0)
	for rows.Next() {
		var g Gateway
		if err := rows.Scan(&g.ID, &g.Name, &g.Model, &g.Ports); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (r *Repository) GetGateway(ctx context.Context, tenantID, gatewayID string) (Gateway, error) {
	var g Gateway
	err := r.db.QueryRowContext(ctx, `SELECT id::text,name,model,port_count FROM gateways WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, gatewayID).Scan(&g.ID, &g.Name, &g.Model, &g.Ports)
	return g, err
}

// LineGateway returns the gateway a line sits on.
func (r *Repository) LineGateway(ctx context.Context, tenantID, lineID string) (Gateway, error) {
	var g Gateway
	err := r.db.QueryRowContext(ctx, `SELECT g.id::text,g.name,g.model,g.port_count FROM sip_trunks s JOIN gateways g ON g.id=s.gateway_id WHERE s.tenant_id=$1::uuid AND s.id=$2::uuid`, tenantID, lineID).Scan(&g.ID, &g.Name, &g.Model, &g.Ports)
	return g, err
}

// HighestPort is the last port of a gateway that has a line, or 0.
func (r *Repository) HighestPort(ctx context.Context, tenantID, gatewayID string) (int, error) {
	var port int
	err := r.db.QueryRowContext(ctx, `SELECT COALESCE(max(port),0) FROM sip_trunks WHERE tenant_id=$1::uuid AND gateway_id=$2::uuid`, tenantID, gatewayID).Scan(&port)
	return port, err
}

func (r *Repository) CreateGateway(ctx context.Context, tenantID string, g Gateway) (Gateway, error) {
	err := r.db.QueryRowContext(ctx, `INSERT INTO gateways(tenant_id,name,model,port_count) VALUES($1::uuid,$2,$3,$4) RETURNING id::text`, tenantID, g.Name, g.Model, g.Ports).Scan(&g.ID)
	return g, err
}

func (r *Repository) UpdateGateway(ctx context.Context, tenantID string, g Gateway) error {
	result, err := r.db.ExecContext(ctx, `UPDATE gateways SET name=$3,model=$4,port_count=$5 WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, g.ID, g.Name, g.Model, g.Ports)
	if err != nil {
		return err
	}
	return requireRow(result)
}

// DeleteGateway fails with a foreign key violation while a line sits on it.
func (r *Repository) DeleteGateway(ctx context.Context, tenantID, gatewayID string) error {
	result, err := r.db.ExecContext(ctx, `DELETE FROM gateways WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, gatewayID)
	if err != nil {
		return err
	}
	return requireRow(result)
}

// FreePort returns the first gateway port with no line, making a gateway if
// every one is full or there is none. The caller keeps lines from being added
// meanwhile.
func (r *Repository) FreePort(ctx context.Context, tenantID string) (string, int, error) {
	var gatewayID string
	var port int
	err := r.db.QueryRowContext(ctx, `SELECT g.id::text,p FROM gateways g CROSS JOIN generate_series(1,g.port_count) p
		WHERE g.tenant_id=$1::uuid AND NOT EXISTS(SELECT 1 FROM sip_trunks s WHERE s.gateway_id=g.id AND s.port=p)
		ORDER BY g.name,g.id,p LIMIT 1`, tenantID).Scan(&gatewayID, &port)
	if !errors.Is(err, sql.ErrNoRows) {
		return gatewayID, port, err
	}
	all, err := r.ListGateways(ctx, tenantID)
	if err != nil {
		return "", 0, err
	}
	name := "PSTN gateway"
	if len(all) > 0 {
		name = fmt.Sprintf("PSTN gateway %d", len(all)+1)
	}
	made, err := r.CreateGateway(ctx, tenantID, Gateway{Name: name, Model: "other", Ports: 8})
	return made.ID, 1, err
}

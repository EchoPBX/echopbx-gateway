package extensions

import (
	"context"
	"database/sql"
	"sort"
)

// Line is a PSTN gateway FXO line: a SIP account of its own in one tenant.
// Ciphertext is the encrypted SIP password.
type Line struct {
	ID            string
	Name          string
	Username      string
	InboundNumber string
	State         string
	Ciphertext    []byte
}

// Lines returns the tenant's PSTN gateway lines in name order.
func (r *Repository) Lines(ctx context.Context, tenantID string) ([]Line, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id::text,name,auth_username,inbound_number,provisioning_state,secret_ciphertext FROM sip_trunks WHERE tenant_id=$1::uuid AND provider='pstn' ORDER BY name,id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Line, 0)
	for rows.Next() {
		var line Line
		if err := rows.Scan(&line.ID, &line.Name, &line.Username, &line.InboundNumber, &line.State, &line.Ciphertext); err != nil {
			return nil, err
		}
		out = append(out, line)
	}
	return out, rows.Err()
}

// OutsideCallers returns the SIP endpoints of the tenant's devices that may dial
// out through its lines: enabled extensions with outside calls switched on, and
// only the devices that are on.
func (r *Repository) OutsideCallers(ctx context.Context, tenantID string) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT sip_endpoint_id,softphone_enabled,sip_enabled FROM extensions WHERE tenant_id=$1::uuid AND enabled=TRUE AND outside_calls_enabled=TRUE`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var endpoint string
		var softphone, external bool
		if err := rows.Scan(&endpoint, &softphone, &external); err != nil {
			return nil, err
		}
		if softphone {
			out = append(out, endpoint)
		}
		if external {
			out = append(out, endpoint+"_sip")
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// SetTrunkState records the provisioning state of one of the tenant's trunks.
func (r *Repository) SetTrunkState(ctx context.Context, tenantID, trunkID, state string) error {
	result, err := r.db.ExecContext(ctx, `UPDATE sip_trunks SET provisioning_state=$3,updated_at=now() WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, trunkID, state)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

// UpdateLine renames a line and changes the number its incoming calls ring and,
// unless port is 0, the port it sits on.
func (r *Repository) UpdateLine(ctx context.Context, tenantID, lineID, name, inboundNumber string, port int) error {
	result, err := r.db.ExecContext(ctx, `UPDATE sip_trunks SET name=$3,inbound_number=$4,port=CASE WHEN gateway_id IS NULL THEN port ELSE COALESCE(NULLIF($5,0),port) END,updated_at=now() WHERE tenant_id=$1::uuid AND id=$2::uuid AND provider='pstn'`, tenantID, lineID, name, inboundNumber, port)
	if err != nil {
		return err
	}
	return requireRow(result)
}

// SetLineSecret replaces a line's encrypted SIP password.
func (r *Repository) SetLineSecret(ctx context.Context, tenantID, lineID string, ciphertext []byte) error {
	result, err := r.db.ExecContext(ctx, `UPDATE sip_trunks SET secret_ciphertext=$3,updated_at=now() WHERE tenant_id=$1::uuid AND id=$2::uuid AND provider='pstn'`, tenantID, lineID, ciphertext)
	if err != nil {
		return err
	}
	return requireRow(result)
}

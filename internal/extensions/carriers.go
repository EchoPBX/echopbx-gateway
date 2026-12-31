package extensions

import "context"

// Carrier is one of a tenant's outside lines that calls go out on.
type Carrier struct {
	ID, Name, SIPDomain, OutboundProxy, AuthType, AuthUsername, State string
	Ciphertext                                                        []byte
}

// Carriers returns the tenant's trunks that are not PSTN gateway lines.
func (r *Repository) Carriers(ctx context.Context, tenantID string) ([]Carrier, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id::text,name,sip_domain,outbound_proxy,auth_type,auth_username,provisioning_state,secret_ciphertext FROM sip_trunks WHERE tenant_id=$1::uuid AND provider<>'pstn' AND enabled ORDER BY name,id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Carrier, 0)
	for rows.Next() {
		var c Carrier
		if err := rows.Scan(&c.ID, &c.Name, &c.SIPDomain, &c.OutboundProxy, &c.AuthType, &c.AuthUsername, &c.State, &c.Ciphertext); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

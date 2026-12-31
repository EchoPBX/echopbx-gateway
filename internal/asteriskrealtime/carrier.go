package asteriskrealtime

import (
	"context"
	"database/sql"
	"errors"
)

// carrierContext is never declared, so a call arriving on a carrier's endpoint
// has nowhere to go. Incoming calls from carriers are not handled yet.
const carrierContext = "echopbx-carrier-rejected"

// Carrier is an outside line that calls go out on, such as a SIP trunk at a
// provider. Without a username the provider recognises this server's address.
type Carrier struct {
	ID, Transport, Domain, Proxy, Username, Password string
}

// ProvisionCarrier writes, or rewrites, the endpoint of a carrier.
func (p *Projector) ProvisionCarrier(ctx context.Context, carrier Carrier) error {
	if !p.Ready() {
		return sql.ErrConnDone
	}
	// Asterisk's column is this short.
	if len(carrier.Domain) > 40 {
		return errors.New("the SIP domain is longer than Asterisk accepts")
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockEndpoint(ctx, tx, carrier.ID); err != nil {
		return err
	}
	var marker sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT set_var FROM ps_endpoints WHERE id=$1 FOR UPDATE`, carrier.ID).Scan(&marker)
	if err == nil && marker.String != "ECHOPBX_MANAGED=yes" {
		return errors.New("PJSIP endpoint id is already owned by another configuration")
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, table := range []string{"ps_endpoints", "ps_auths", "ps_aors"} {
		if _, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE id=$1`, carrier.ID); err != nil {
			return err
		}
	}
	proxy := ""
	if carrier.Proxy != "" {
		proxy = "sip:" + carrier.Proxy
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO ps_aors (id, contact) VALUES ($1, $2)`, carrier.ID, "sip:"+carrier.Domain); err != nil {
		return err
	}
	auth := ""
	if carrier.Username != "" {
		auth = carrier.ID
		if _, err = tx.ExecContext(ctx, `INSERT INTO ps_auths (id, auth_type, username, password) VALUES ($1, 'userpass', $2, $3)`, carrier.ID, carrier.Username, carrier.Password); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO ps_endpoints (id, transport, aors, outbound_auth, outbound_proxy, context, disallow, allow, direct_media, from_domain, identify_by, set_var)
		VALUES ($1, $2, $1, NULLIF($3,''), NULLIF($4,''), $5, 'all', 'alaw,ulaw', 'no', $6, 'ip', 'ECHOPBX_MANAGED=yes')`,
		carrier.ID, carrier.Transport, auth, proxy, carrierContext, carrier.Domain); err != nil {
		return err
	}
	return tx.Commit()
}

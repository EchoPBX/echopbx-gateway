package extensions

import (
	"context"
	"database/sql"
	"errors"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
)

// TenantLink is a link as one of its two tenants sees it. Requester asked and
// Target has to accept. State is pending, accepted or revoked.
type TenantLink struct {
	ID        string
	Requester Tenant
	Target    Tenant
	State     string
}

// PeerExtension is an extension that the other side of a link has chosen. Only
// its number and name are shown.
type PeerExtension struct {
	Number string `json:"number"`
	Name   string `json:"name"`
}

var (
	ErrLinkExists    = errors.New("these tenants already have a link")
	ErrLinkSelf      = errors.New("a tenant cannot link to itself")
	ErrLinkState     = errors.New("the link is not in a state that allows this")
	ErrLinkExtension = errors.New("only this tenant's enabled extensions can be chosen")
)

// linkColumns and linkFrom read a link with both of its tenants.
const (
	linkColumns = `l.id::text,rq.id::text,rq.number,rq.name,tg.id::text,tg.number,tg.name,l.state`
	linkFrom    = ` FROM tenant_links l JOIN tenants rq ON rq.id=l.requester_id JOIN tenants tg ON tg.id=l.target_id`
)

// rowQuerier is implemented by *sql.DB and *sql.Tx.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func scanLink(row interface{ Scan(...any) error }) (TenantLink, error) {
	var l TenantLink
	err := row.Scan(&l.ID, &l.Requester.ID, &l.Requester.Number, &l.Requester.Name, &l.Target.ID, &l.Target.Number, &l.Target.Name, &l.State)
	return l, err
}

// requireParty answers sql.ErrNoRows unless tenantID is one of the link's two
// tenants, so a stranger learns nothing about the link.
func requireParty(ctx context.Context, q rowQuerier, tenantID, linkID string) error {
	var found bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tenant_links l WHERE l.id=$2::uuid AND $1::uuid IN (l.requester_id,l.target_id))`, tenantID, linkID).Scan(&found)
	if err != nil {
		return noRowsForBadID(err)
	}
	if !found {
		return sql.ErrNoRows
	}
	return nil
}

// lockLink locks a link that tenantID is a party to. It reports the state and
// whether tenantID is the target. sql.ErrNoRows means tenantID is not a party.
func lockLink(ctx context.Context, tx *sql.Tx, tenantID, linkID string) (state string, target bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT l.state,l.target_id=$1::uuid FROM tenant_links l WHERE l.id=$2::uuid AND $1::uuid IN (l.requester_id,l.target_id) FOR UPDATE`, tenantID, linkID).Scan(&state, &target)
	return state, target, noRowsForBadID(err)
}

// CreateLink records a request from requesterID to the tenant with targetNumber.
// Each pair of tenants has at most one link, in either direction.
func (r *Repository) CreateLink(ctx context.Context, requesterID string, targetNumber int, userID string) (TenantLink, error) {
	var targetID string
	var self bool
	err := r.db.QueryRowContext(ctx, `SELECT id::text,id=$2::uuid FROM tenants WHERE number=$1`, targetNumber, requesterID).Scan(&targetID, &self)
	if err != nil {
		return TenantLink{}, err
	}
	if self {
		return TenantLink{}, ErrLinkSelf
	}
	var id string
	err = r.db.QueryRowContext(ctx, `INSERT INTO tenant_links(requester_id,target_id,requested_by) VALUES($1::uuid,$2::uuid,$3::uuid) RETURNING id::text`, requesterID, targetID, userID).Scan(&id)
	if isPQ(err, "23505") {
		return TenantLink{}, ErrLinkExists
	}
	if err != nil {
		return TenantLink{}, err
	}
	return r.Link(ctx, requesterID, id)
}

// Links lists the links a tenant is a party to, oldest first.
func (r *Repository) Links(ctx context.Context, tenantID string) ([]TenantLink, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+linkColumns+linkFrom+` WHERE $1::uuid IN (l.requester_id,l.target_id) ORDER BY l.created_at,l.id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TenantLink, 0)
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// Link returns one link to a tenant that is a party to it.
func (r *Repository) Link(ctx context.Context, tenantID, linkID string) (TenantLink, error) {
	l, err := scanLink(r.db.QueryRowContext(ctx, `SELECT `+linkColumns+linkFrom+` WHERE l.id=$2::uuid AND $1::uuid IN (l.requester_id,l.target_id)`, tenantID, linkID))
	return l, noRowsForBadID(err)
}

// AcceptLink makes a pending link accepted. Only the target may accept.
func (r *Repository) AcceptLink(ctx context.Context, targetTenantID, linkID, userID string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	state, target, err := lockLink(ctx, tx, targetTenantID, linkID)
	if err != nil {
		return err
	}
	if !target || state != "pending" {
		return ErrLinkState
	}
	if _, err = tx.ExecContext(ctx, `UPDATE tenant_links SET state='accepted',accepted_by=$2::uuid WHERE id=$1::uuid`, linkID, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkLinkRevoked stops an accepted link from being callable. The row stays
// until the caller removes the rows in Asterisk and calls DeleteLink.
func (r *Repository) MarkLinkRevoked(ctx context.Context, tenantID, linkID string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	state, _, err := lockLink(ctx, tx, tenantID, linkID)
	if err != nil {
		return err
	}
	if state == "pending" {
		return ErrLinkState
	}
	if _, err = tx.ExecContext(ctx, `UPDATE tenant_links SET state='revoked' WHERE id=$1::uuid`, linkID); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteLink removes a link, and with it both sides' chosen extensions. Either
// party may remove it: a requester cancels, a target rejects, and either revokes.
func (r *Repository) DeleteLink(ctx context.Context, tenantID, linkID string) error {
	result, err := r.db.ExecContext(ctx, `DELETE FROM tenant_links WHERE id=$2::uuid AND $1::uuid IN (requester_id,target_id)`, tenantID, linkID)
	if err != nil {
		return noRowsForBadID(err)
	}
	return requireRow(result)
}

// SetLinkExtensions replaces this tenant's list of extensions for the other side.
// It needs an accepted link, and every ID must be one of this tenant's enabled
// extensions; otherwise nothing changes.
func (r *Repository) SetLinkExtensions(ctx context.Context, tenantID, linkID string, extensionIDs []string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	state, _, err := lockLink(ctx, tx, tenantID, linkID)
	if err != nil {
		return err
	}
	if state != "accepted" {
		return ErrLinkState
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM tenant_link_extensions WHERE link_id=$1::uuid AND tenant_id=$2::uuid`, linkID, tenantID); err != nil {
		return err
	}
	for _, id := range extensionIDs {
		var extensionID string
		err = tx.QueryRowContext(ctx, `SELECT id::text FROM extensions WHERE tenant_id=$1::uuid AND id=$2::uuid AND enabled=TRUE`, tenantID, id).Scan(&extensionID)
		// A malformed ID fails the cast, which is the same answer as an unknown one.
		if errors.Is(err, sql.ErrNoRows) || isPQ(err, "22P02") {
			return ErrLinkExtension
		}
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO tenant_link_extensions(link_id,tenant_id,extension_id) VALUES($1::uuid,$2::uuid,$3::uuid) ON CONFLICT DO NOTHING`, linkID, tenantID, extensionID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LinkExtensionIDs returns the extension IDs that tenantID has chosen for the other side.
func (r *Repository) LinkExtensionIDs(ctx context.Context, tenantID, linkID string) ([]string, error) {
	if err := requireParty(ctx, r.db, tenantID, linkID); err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, `SELECT extension_id::text FROM tenant_link_extensions WHERE link_id=$1::uuid AND tenant_id=$2::uuid ORDER BY extension_id`, linkID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// LinkExtensions returns the extensions that ofTenantID has chosen, by number.
func (r *Repository) LinkExtensions(ctx context.Context, ofTenantID, linkID string) ([]PeerExtension, error) {
	if err := requireParty(ctx, r.db, ofTenantID, linkID); err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, `SELECT e.extension,e.display_name FROM tenant_link_extensions x JOIN extensions e ON e.tenant_id=x.tenant_id AND e.id=x.extension_id WHERE x.link_id=$1::uuid AND x.tenant_id=$2::uuid ORDER BY e.extension`, linkID, ofTenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PeerExtension, 0)
	for rows.Next() {
		var p PeerExtension
		if err := rows.Scan(&p.Number, &p.Name); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// LinkTargets returns what a tenant may dial: the enabled extensions that the
// other side of each accepted link has chosen. excludeTenantID, when not empty,
// leaves out one other tenant, such as one that is being deleted.
func (r *Repository) LinkTargets(ctx context.Context, callerTenantID, excludeTenantID string) ([]dialplan.LinkRoute, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT c.number,p.number,e.extension,e.softphone_enabled,e.sip_enabled
		FROM tenant_links l
		JOIN tenants c ON c.id=$1::uuid AND c.id IN (l.requester_id,l.target_id)
		JOIN tenants p ON p.id IN (l.requester_id,l.target_id) AND p.id<>c.id
		JOIN tenant_link_extensions x ON x.link_id=l.id AND x.tenant_id=p.id
		JOIN extensions e ON e.tenant_id=x.tenant_id AND e.id=x.extension_id AND e.enabled=TRUE
		WHERE l.state='accepted' AND p.id IS DISTINCT FROM NULLIF($2,'')::uuid
		ORDER BY p.number,e.extension`, callerTenantID, excludeTenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]dialplan.LinkRoute, 0)
	for rows.Next() {
		var route dialplan.LinkRoute
		if err := rows.Scan(&route.Caller, &route.Callee, &route.Number, &route.Softphone, &route.External); err != nil {
			return nil, err
		}
		out = append(out, route)
	}
	return out, rows.Err()
}

// LinkPeers returns the other tenants of accepted and revoked links: the ones
// whose Asterisk rows may still name this tenant.
func (r *Repository) LinkPeers(ctx context.Context, tenantID string) ([]Tenant, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT p.id::text,p.number,p.name FROM tenant_links l JOIN tenants p ON p.id=CASE WHEN l.requester_id=$1::uuid THEN l.target_id ELSE l.requester_id END WHERE $1::uuid IN (l.requester_id,l.target_id) AND l.state IN ('accepted','revoked') ORDER BY p.number`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Tenant, 0)
	for rows.Next() {
		var t Tenant
		if err := rows.Scan(&t.ID, &t.Number, &t.Name); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RemoveFromLinks un-chooses an extension on every link, for when it is deleted
// or its number is reused.
func (r *Repository) RemoveFromLinks(ctx context.Context, tenantID, extensionID string) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM tenant_link_extensions WHERE tenant_id=$1::uuid AND extension_id=$2::uuid`, tenantID, extensionID)
	return err
}

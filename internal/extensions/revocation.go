package extensions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lib/pq"
)

// ErrRevocation means phone access could not be cut, so the change that needed
// it was not made. Repeating the request tries again.
var ErrRevocation = errors.New("the extension's phone access could not be revoked")

// Revoked is one extension whose credentials a change must kill.
type Revoked struct {
	TenantID     string
	TenantNumber int
	ExtensionID  string
	EndpointID   string
	State        string
	// Users are everyone assigned before the change.
	Users []string
}

// Credentials are the new sealed passwords of a revoked extension.
type Credentials struct{ Softphone, External []byte }

// Revoker replaces an extension's passwords in Asterisk and drops its
// registrations.
type Revoker func(context.Context, Revoked) (Credentials, error)

// OnRevoke sets how credentials are revoked. Changes that take phone access away
// call it before they commit and fail if it fails.
func (r *Repository) OnRevoke(revoke Revoker) { r.revoke = revoke }

// revokeAssigned revokes the extensions assigned to userID. An empty tenantID
// means in every tenant, an empty extensionID every extension. It runs before
// the assignments change. The new passwords belong to the transaction, so nobody
// can read them until the access is gone.
func (r *Repository) revokeAssigned(ctx context.Context, tx *sql.Tx, userID, tenantID, extensionID string) error {
	if r.revoke == nil {
		return nil
	}
	// Locking the memberships holds back new assignments, which would otherwise
	// hand out a password this change does not replace.
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM tenant_memberships WHERE user_id=$1::uuid AND ($2='' OR tenant_id::text=lower($2)) ORDER BY tenant_id FOR UPDATE`, userID, tenantID); err != nil {
		return noRowsForBadID(err)
	}
	// sip_enabled is read so that a database without migration 013 fails here,
	// before Asterisk is given passwords that could not be stored.
	rows, err := tx.QueryContext(ctx, `SELECT e.tenant_id::text,t.number,e.id::text,e.sip_endpoint_id,e.provisioning_state,e.sip_enabled,
			ARRAY(SELECT a.user_id::text FROM user_extensions a WHERE a.extension_id=e.id)
		FROM extensions e JOIN tenants t ON t.id=e.tenant_id JOIN user_extensions ue ON ue.tenant_id=e.tenant_id AND ue.extension_id=e.id
		WHERE ue.user_id=$1::uuid AND ($2='' OR e.tenant_id::text=lower($2)) AND ($3='' OR e.id::text=lower($3))
		ORDER BY e.id FOR UPDATE OF e`, userID, tenantID, extensionID)
	if err != nil {
		return noRowsForBadID(err)
	}
	defer rows.Close()
	var affected []Revoked
	for rows.Next() {
		var a Revoked
		var users pq.StringArray
		var external bool
		if err := rows.Scan(&a.TenantID, &a.TenantNumber, &a.ExtensionID, &a.EndpointID, &a.State, &external, &users); err != nil {
			return err
		}
		a.Users = users
		affected = append(affected, a)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range affected {
		credentials, err := r.revoke(ctx, a)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrRevocation, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE extensions SET sip_password_ciphertext=$2,
			sip_password_external_ciphertext=CASE WHEN sip_enabled THEN $3::bytea END, updated_at=now() WHERE id=$1::uuid`,
			a.ExtensionID, credentials.Softphone, credentials.External); err != nil {
			return err
		}
	}
	return nil
}

// phonePermissions let a member use a phone. An extension's password both
// registers it and places calls, so losing either one revokes it.
var phonePermissions = []string{"calls.register_extension", "calls.make_call"}

// rolePhonePermissions are the phone permissions members holding a role have.
func rolePhonePermissions(ctx context.Context, tx *sql.Tx, tenantID, role string) ([]string, error) {
	if slices.ContainsFunc([]string{"owner", "admin"}, func(name string) bool { return strings.EqualFold(name, role) }) {
		return phonePermissions, nil
	}
	var held pq.StringArray
	err := tx.QueryRowContext(ctx, `SELECT ARRAY(SELECT permission FROM role_permissions WHERE tenant_id=$1::uuid AND role_name=$2 AND permission=ANY($3))`, tenantID, role, pq.Array(phonePermissions)).Scan(&held)
	return held, err
}

// losesPhoneAccess reports whether a phone permission held before is gone.
func losesPhoneAccess(before, after []string) bool {
	return slices.ContainsFunc(before, func(permission string) bool { return !slices.Contains(after, permission) })
}

// membersLosingPhones revokes for the members selected by query, which yields
// user and tenant ids and leaves out platform admins.
func (r *Repository) membersLosingPhones(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var members [][2]string
	for rows.Next() {
		var member [2]string
		if err := rows.Scan(&member[0], &member[1]); err != nil {
			return err
		}
		members = append(members, member)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, member := range members {
		if err := r.revokeAssigned(ctx, tx, member[0], member[1], ""); err != nil {
			return err
		}
	}
	return nil
}

// AssignedUsers lists who is assigned to an extension.
func (r *Repository) AssignedUsers(ctx context.Context, tenantID, extensionID string) ([]string, error) {
	var users pq.StringArray
	err := r.db.QueryRowContext(ctx, `SELECT ARRAY(SELECT user_id::text FROM user_extensions WHERE tenant_id=$1::uuid AND extension_id=$2::uuid)`, tenantID, extensionID).Scan(&users)
	return users, err
}

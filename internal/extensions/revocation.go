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

// lostAccess says which extensions a change takes away from a user.
type lostAccess struct {
	// assigned: every extension assigned to them.
	assigned bool
	// issued: every extension whose current external password they were given,
	issued bool
	// except, when this is set, those still assigned to them.
	keepsAssigned bool
}

// everything is lost by leaving a tenant or losing the account.
var everything = lostAccess{assigned: true, issued: true}

func (l lostAccess) nothing() bool { return !l.assigned && !l.issued }

// lost compares the phone access of a role before and after a change.
func lost(before, after []string) lostAccess {
	gone := func(permission string) bool {
		return slices.Contains(before, permission) && !slices.Contains(after, permission)
	}
	phones := slices.ContainsFunc(phonePermissions, gone)
	// An assigned user with both phone permissions may still have the password.
	entitled := !slices.ContainsFunc(phonePermissions, func(permission string) bool { return !slices.Contains(after, permission) })
	return lostAccess{assigned: phones, issued: phones || gone(managePermission), keepsAssigned: !phones && entitled}
}

// revokeLost revokes the extensions userID loses. An empty tenantID means in every
// tenant, an empty extensionID every extension. It runs before the assignments
// change. The new passwords belong to the transaction, so nobody can read them
// until the access is gone.
func (r *Repository) revokeLost(ctx context.Context, tx *sql.Tx, userID, tenantID, extensionID string, access lostAccess) error {
	if r.revoke == nil || access.nothing() {
		return nil
	}
	// Locking the memberships holds back new assignments, which would otherwise
	// hand out a password this change does not replace.
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM tenant_memberships WHERE user_id=$1::uuid AND ($2='' OR tenant_id::text=lower($2)) ORDER BY tenant_id FOR UPDATE`, userID, tenantID); err != nil {
		return noRowsForBadID(err)
	}
	// The columns of migration 013 are read so that a database without it fails
	// here, before Asterisk is given passwords that could not be stored.
	rows, err := tx.QueryContext(ctx, `SELECT e.tenant_id::text,t.number,e.id::text,e.sip_endpoint_id,e.provisioning_state,e.sip_enabled,
			ARRAY(SELECT a.user_id::text FROM user_extensions a WHERE a.extension_id=e.id)
		FROM extensions e JOIN tenants t ON t.id=e.tenant_id
		CROSS JOIN LATERAL (SELECT EXISTS(SELECT 1 FROM user_extensions ue WHERE ue.extension_id=e.id AND ue.user_id=$1::uuid) AS mine) held
		WHERE ($2='' OR e.tenant_id::text=lower($2)) AND ($3='' OR e.id::text=lower($3))
			AND (($4 AND held.mine) OR ($5 AND e.sip_password_external_issued_to=$1::uuid AND NOT ($6 AND held.mine)))
		ORDER BY e.id FOR UPDATE OF e`, userID, tenantID, extensionID, access.assigned, access.issued, access.keepsAssigned)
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
			sip_password_external_ciphertext=CASE WHEN sip_enabled THEN $3::bytea END,
			sip_password_external_issued_to=NULL, updated_at=now() WHERE id=$1::uuid`,
			a.ExtensionID, credentials.Softphone, credentials.External); err != nil {
			return err
		}
	}
	return nil
}

// phonePermissions let a member use a phone. An extension's password both
// registers it and places calls, so losing either one revokes it.
var phonePermissions = []string{"calls.register_extension", "calls.make_call"}

// managePermission lets a member be given the password of any extension.
const managePermission = "extensions.manage"

// accessPermissions are every permission that gives access to a password.
var accessPermissions = append([]string{managePermission}, phonePermissions...)

// rolePhonePermissions are the accessPermissions members holding a role have.
func rolePhonePermissions(ctx context.Context, tx *sql.Tx, tenantID, role string) ([]string, error) {
	if slices.ContainsFunc([]string{"owner", "admin"}, func(name string) bool { return strings.EqualFold(name, role) }) {
		return accessPermissions, nil
	}
	var held pq.StringArray
	err := tx.QueryRowContext(ctx, `SELECT ARRAY(SELECT permission FROM role_permissions WHERE tenant_id=$1::uuid AND role_name=$2 AND permission=ANY($3))`, tenantID, role, pq.Array(accessPermissions)).Scan(&held)
	return held, err
}

// membersLosing revokes for the members selected by query, which yields user
// and tenant ids and leaves out platform admins.
func (r *Repository) membersLosing(ctx context.Context, tx *sql.Tx, access lostAccess, query string, args ...any) error {
	members, err := stringPairs(ctx, tx, query, args...)
	if err != nil {
		return err
	}
	for _, member := range members {
		if err := r.revokeLost(ctx, tx, member[0], member[1], "", access); err != nil {
			return err
		}
	}
	return nil
}

// revokeDemoted revokes what userID had only as a platform admin. That reaches
// tenants they are not a member of, where they were given a password.
func (r *Repository) revokeDemoted(ctx context.Context, tx *sql.Tx, userID string) error {
	tenants, err := stringPairs(ctx, tx, `SELECT t.tenant_id::text,COALESCE(m.role,'')
		FROM (SELECT tenant_id FROM tenant_memberships WHERE user_id=$1::uuid
			UNION SELECT tenant_id FROM extensions WHERE sip_password_external_issued_to=$1::uuid) t
		LEFT JOIN tenant_memberships m ON m.tenant_id=t.tenant_id AND m.user_id=$1::uuid
		ORDER BY t.tenant_id`, userID)
	if err != nil {
		return err
	}
	for _, tenant := range tenants {
		var keeps []string
		if role := tenant[1]; role != "" {
			if keeps, err = rolePhonePermissions(ctx, tx, tenant[0], role); err != nil {
				return err
			}
		}
		if err := r.revokeLost(ctx, tx, userID, tenant[0], "", lost(accessPermissions, keeps)); err != nil {
			return err
		}
	}
	return nil
}

func stringPairs(ctx context.Context, tx *sql.Tx, query string, args ...any) ([][2]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var pair [2]string
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			return nil, err
		}
		out = append(out, pair)
	}
	return out, rows.Err()
}

// AssignedUsers lists who is assigned to an extension.
func (r *Repository) AssignedUsers(ctx context.Context, tenantID, extensionID string) ([]string, error) {
	var users pq.StringArray
	err := r.db.QueryRowContext(ctx, `SELECT ARRAY(SELECT user_id::text FROM user_extensions WHERE tenant_id=$1::uuid AND extension_id=$2::uuid)`, tenantID, extensionID).Scan(&users)
	return users, err
}

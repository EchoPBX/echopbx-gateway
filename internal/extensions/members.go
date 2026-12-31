package extensions

import (
	"context"
	"database/sql"
	"errors"
	"slices"
)

var (
	ErrLastOwner   = errors.New("the last owner or admin of a tenant cannot be removed or demoted")
	ErrOwnerOnly   = errors.New("only an owner can grant or remove the owner role")
	ErrAdminOnly   = errors.New("only an owner or admin can grant or remove the admin role")
	ErrRoleUnknown = errors.New("role does not exist")
)

// ListUsers lists the tenant's members; Role is the role in this tenant.
func (r *Repository) ListUsers(ctx context.Context, tenantID string) ([]User, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT u.id::text,u.email,u.display_name,m.role FROM tenant_memberships m JOIN users u ON u.id=m.user_id WHERE m.tenant_id=$1::uuid AND u.active=TRUE ORDER BY u.display_name`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]User, 0)
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Email, &u.Name, &u.Role); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// GetUser returns sql.ErrNoRows for anyone who is not a member of the tenant.
func (r *Repository) GetUser(ctx context.Context, tenantID, userID string) (User, error) {
	var u User
	err := r.db.QueryRowContext(ctx, `SELECT u.id::text,u.email,u.display_name,m.role FROM tenant_memberships m JOIN users u ON u.id=m.user_id WHERE m.tenant_id=$1::uuid AND u.id=$2::uuid AND u.active=TRUE`, tenantID, userID).Scan(&u.ID, &u.Email, &u.Name, &u.Role)
	return u, noRowsForBadID(err)
}

// SetUserRole changes a member's role in one tenant.
func (r *Repository) SetUserRole(ctx context.Context, tenantID, userID, role, actorRole string) error {
	return r.changeMember(ctx, tenantID, userID, role, actorRole)
}

// RemoveMember removes the membership with the tenant's assignments and
// contacts for that user. The account and the call history are kept.
func (r *Repository) RemoveMember(ctx context.Context, tenantID, userID, actorRole string) error {
	return r.changeMember(ctx, tenantID, userID, "", actorRole)
}

// changeMember sets the member's role, or removes the member when role is empty.
func (r *Repository) changeMember(ctx context.Context, tenantID, userID, role, actorRole string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Changes to one tenant's members take turns; see keepsAdministrators.
	var locked string
	if err = tx.QueryRowContext(ctx, `SELECT id::text FROM tenants WHERE id=$1::uuid FOR NO KEY UPDATE`, tenantID).Scan(&locked); err != nil {
		return noRowsForBadID(err)
	}
	var current string
	err = tx.QueryRowContext(ctx, `SELECT m.role FROM tenant_memberships m JOIN users u ON u.id=m.user_id WHERE m.tenant_id=$1::uuid AND m.user_id=$2::uuid AND u.active=TRUE`, tenantID, userID).Scan(&current)
	if err != nil {
		return noRowsForBadID(err)
	}
	if err = MayGrant(actorRole, current, role); err != nil {
		return err
	}
	if role != "" && role != current {
		if err = checkHoldsRole(ctx, tx, tenantID, actorRole, role); err != nil {
			return err
		}
	}
	if err = keepsAdministrators(ctx, tx, tenantID, current, role); err != nil {
		return err
	}
	// Removal cuts all access; a role with less of it cuts what is lost, except
	// for a platform admin, who keeps every permission.
	access := everything
	if role != "" {
		var had, keeps []string
		var platformAdmin bool
		if had, err = rolePhonePermissions(ctx, tx, tenantID, current); err != nil {
			return err
		}
		if keeps, err = rolePhonePermissions(ctx, tx, tenantID, role); err != nil {
			return err
		}
		if err = tx.QueryRowContext(ctx, `SELECT platform_admin FROM users WHERE id=$1::uuid`, userID).Scan(&platformAdmin); err != nil {
			return err
		}
		var exists bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM roles WHERE tenant_id=$1::uuid AND name=$2)`, tenantID, role).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrRoleUnknown
		}
		access = lost(had, keeps)
		if platformAdmin {
			access = lostAccess{}
		}
	}
	if err = r.revokeLost(ctx, tx, userID, tenantID, "", access); err != nil {
		return err
	}
	if role == "" {
		// An invite still pending for this address would let them back in.
		if _, err = tx.ExecContext(ctx, `DELETE FROM invite_tenants g USING invites i, users u WHERE g.invite_id=i.id AND g.tenant_id=$1::uuid AND u.id=$2::uuid AND i.accepted_at IS NULL AND lower(i.email)=lower(u.email)`, tenantID, userID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM contacts WHERE tenant_id=$1::uuid AND user_id=$2::uuid`, tenantID, userID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM tenant_memberships WHERE tenant_id=$1::uuid AND user_id=$2::uuid`, tenantID, userID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE tenant_memberships SET role=$3 WHERE tenant_id=$1::uuid AND user_id=$2::uuid`, tenantID, userID, role)
		if isPQ(err, "23503") {
			return ErrRoleUnknown
		}
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// MayGrant says whether a member with actorRole may handle the given roles:
// owner is for owners, and admin is for owners and admins. A custom role that
// manages users must not be able to reach either.
func MayGrant(actorRole string, roles ...string) error {
	if actorRole == "owner" {
		return nil
	}
	if slices.Contains(roles, "owner") {
		return ErrOwnerOnly
	}
	if actorRole != "admin" && slices.Contains(roles, "admin") {
		return ErrAdminOnly
	}
	return nil
}

// keepsAdministrators refuses to move a member from current to next (empty when
// they leave) if the tenant would lose its last owner, or its last owner or
// admin. The caller holds the tenant row, so that two changes cannot each count
// the other's owner and leave none.
func keepsAdministrators(ctx context.Context, tx *sql.Tx, tenantID, current, next string) error {
	var owners, admins int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE m.role='owner'),count(*) FILTER (WHERE m.role IN ('owner','admin')) FROM tenant_memberships m JOIN users u ON u.id=m.user_id WHERE m.tenant_id=$1::uuid AND u.active=TRUE`, tenantID).Scan(&owners, &admins)
	if err != nil {
		return err
	}
	administers := func(name string) bool { return name == "owner" || name == "admin" }
	if (current == "owner" && next != "owner" && owners == 1) || (administers(current) && !administers(next) && admins == 1) {
		return ErrLastOwner
	}
	return nil
}

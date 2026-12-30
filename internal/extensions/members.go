package extensions

import (
	"context"
	"errors"
)

var (
	ErrLastOwner   = errors.New("the last owner or admin of a tenant cannot be removed or demoted")
	ErrOwnerOnly   = errors.New("only an owner can grant or remove the owner role")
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
func (r *Repository) SetUserRole(ctx context.Context, tenantID, userID, role string, actorIsOwner bool) error {
	return r.changeMember(ctx, tenantID, userID, role, actorIsOwner)
}

// RemoveMember removes the membership with the tenant's assignments and
// contacts for that user. The account and the call history are kept.
func (r *Repository) RemoveMember(ctx context.Context, tenantID, userID string, actorIsOwner bool) error {
	return r.changeMember(ctx, tenantID, userID, "", actorIsOwner)
}

// changeMember sets the member's role, or removes the member when role is empty.
func (r *Repository) changeMember(ctx context.Context, tenantID, userID, role string, actorIsOwner bool) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Changes to one tenant's members take turns, so two of them cannot each
	// count the other's owner and leave none.
	var locked string
	if err = tx.QueryRowContext(ctx, `SELECT id::text FROM tenants WHERE id=$1::uuid FOR NO KEY UPDATE`, tenantID).Scan(&locked); err != nil {
		return noRowsForBadID(err)
	}
	var current string
	var owners, admins int
	err = tx.QueryRowContext(ctx, `SELECT m.role FROM tenant_memberships m JOIN users u ON u.id=m.user_id WHERE m.tenant_id=$1::uuid AND m.user_id=$2::uuid AND u.active=TRUE`, tenantID, userID).Scan(&current)
	if err != nil {
		return noRowsForBadID(err)
	}
	if !actorIsOwner && (current == "owner" || role == "owner") {
		return ErrOwnerOnly
	}
	err = tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE m.role='owner'),count(*) FILTER (WHERE m.role IN ('owner','admin')) FROM tenant_memberships m JOIN users u ON u.id=m.user_id WHERE m.tenant_id=$1::uuid AND u.active=TRUE`, tenantID).Scan(&owners, &admins)
	if err != nil {
		return err
	}
	administers := func(name string) bool { return name == "owner" || name == "admin" }
	if (current == "owner" && role != "owner" && owners == 1) || (administers(current) && !administers(role) && admins == 1) {
		return ErrLastOwner
	}
	if role == "" {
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

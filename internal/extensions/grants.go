package extensions

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lib/pq"
)

var ErrPermissionNotHeld = errors.New("you can only grant permissions that you hold")

type rowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// CheckPermissionGrant refuses permissions that actorRole does not hold in the
// tenant. Owners and admins hold them all.
func (r *Repository) CheckPermissionGrant(ctx context.Context, tenantID, actorRole string, permissions []string) error {
	if actorRole == "owner" || actorRole == "admin" {
		return nil
	}
	var missing bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM unnest($3::text[]) AS wanted(permission) WHERE wanted.permission NOT IN (SELECT permission FROM role_permissions WHERE tenant_id=$1::uuid AND role_name=$2))`, tenantID, actorRole, pq.Array(permissions)).Scan(&missing)
	if err == nil && missing {
		return ErrPermissionNotHeld
	}
	return err
}

// CheckRoleGrant says whether a member with actorRole may give someone role.
func (r *Repository) CheckRoleGrant(ctx context.Context, tenantID, actorRole, role string) error {
	if err := MayGrant(actorRole, role); err != nil {
		return err
	}
	return checkHoldsRole(ctx, r.db, tenantID, actorRole, role)
}

func checkHoldsRole(ctx context.Context, q rowQueryer, tenantID, actorRole, role string) error {
	if actorRole == "owner" || actorRole == "admin" {
		return nil
	}
	var missing bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM role_permissions wanted WHERE wanted.tenant_id=$1::uuid AND wanted.role_name=$3 AND NOT EXISTS(SELECT 1 FROM role_permissions held WHERE held.tenant_id=$1::uuid AND held.role_name=$2 AND held.permission=wanted.permission))`, tenantID, actorRole, role).Scan(&missing)
	if err == nil && missing {
		return ErrPermissionNotHeld
	}
	return err
}

// inviterMayGrant is true while whoever sent invite i may still give the role of
// grant g. An invite lapses when its sender is removed, demoted or deleted.
const inviterMayGrant = `EXISTS(SELECT 1 FROM users c WHERE c.id=i.created_by AND c.active AND (c.platform_admin OR EXISTS(
	SELECT 1 FROM tenant_memberships m WHERE m.tenant_id=g.tenant_id AND m.user_id=c.id AND (
		m.role='owner'
		OR (m.role='admin' AND g.role<>'owner')
		OR (g.role NOT IN ('owner','admin')
			AND EXISTS(SELECT 1 FROM role_permissions p WHERE p.tenant_id=m.tenant_id AND p.role_name=m.role AND p.permission='users.manage')
			AND NOT EXISTS(SELECT 1 FROM role_permissions wanted WHERE wanted.tenant_id=g.tenant_id AND wanted.role_name=g.role AND NOT EXISTS(
				SELECT 1 FROM role_permissions held WHERE held.tenant_id=m.tenant_id AND held.role_name=m.role AND held.permission=wanted.permission)))))))`

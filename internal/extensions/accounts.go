package extensions

import (
	"context"
	"database/sql"
)

// Account is a user as the platform sees them, across every tenant.
type Account struct {
	ID            string       `json:"id"`
	Email         string       `json:"email"`
	Name          string       `json:"name"`
	PlatformAdmin bool         `json:"platformAdmin"`
	Memberships   []Membership `json:"memberships"`
}

func (r *Repository) ListAccounts(ctx context.Context) ([]Account, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT u.id::text,u.email,u.display_name,u.platform_admin,t.id::text,t.name,t.number,m.role FROM users u LEFT JOIN tenant_memberships m ON m.user_id=u.id LEFT JOIN tenants t ON t.id=m.tenant_id WHERE u.active=TRUE ORDER BY u.display_name,u.id,t.number`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Account, 0)
	for rows.Next() {
		var a Account
		var tenantID, tenantName, role sql.NullString
		var number sql.NullInt64
		if err := rows.Scan(&a.ID, &a.Email, &a.Name, &a.PlatformAdmin, &tenantID, &tenantName, &number, &role); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].ID != a.ID {
			a.Memberships = []Membership{}
			out = append(out, a)
		}
		if tenantID.Valid {
			last := &out[len(out)-1]
			last.Memberships = append(last.Memberships, Membership{TenantID: tenantID.String, TenantName: tenantName.String, TenantNumber: int(number.Int64), Role: role.String})
		}
	}
	return out, rows.Err()
}

// DeleteAccount deletes the account with its memberships, assignments, contacts,
// call history, sessions and pending invites. It refuses the last platform admin
// (ErrLastPlatformAdmin) and anyone a tenant cannot lose (ErrLastOwner).
func (r *Repository) DeleteAccount(ctx context.Context, userID string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Admins are locked before the account itself, in the order SetPlatformAdmin
	// locks them.
	admins, isAdmin, err := lockPlatformAdmins(ctx, tx, userID)
	if err != nil {
		return err
	}
	if isAdmin && admins == 1 {
		return ErrLastPlatformAdmin
	}
	// The row lock also stops the account joining another tenant until commit.
	var email string
	if err = tx.QueryRowContext(ctx, `SELECT lower(email) FROM users WHERE id=$1::uuid FOR UPDATE`, userID).Scan(&email); err != nil {
		return noRowsForBadID(err)
	}
	// Each tenant's row is locked as changeMember locks it.
	if _, err = tx.ExecContext(ctx, `SELECT 1 FROM tenants WHERE id IN (SELECT tenant_id FROM tenant_memberships WHERE user_id=$1::uuid) ORDER BY id FOR NO KEY UPDATE`, userID); err != nil {
		return err
	}
	memberships, err := memberRoles(ctx, tx, userID)
	if err != nil {
		return err
	}
	for tenantID, role := range memberships {
		if err = keepsAdministrators(ctx, tx, tenantID, role, ""); err != nil {
			return err
		}
	}
	if err = r.revokeLost(ctx, tx, userID, "", "", everything); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM invites WHERE lower(email)=$1 AND accepted_at IS NULL`, email); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM users WHERE id=$1::uuid`, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// memberRoles maps each tenant the account belongs to onto its role there.
func memberRoles(ctx context.Context, tx *sql.Tx, userID string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT tenant_id::text,role FROM tenant_memberships WHERE user_id=$1::uuid`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var tenantID, role string
		if err := rows.Scan(&tenantID, &role); err != nil {
			return nil, err
		}
		out[tenantID] = role
	}
	return out, rows.Err()
}

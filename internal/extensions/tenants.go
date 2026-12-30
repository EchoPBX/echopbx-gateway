package extensions

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/lib/pq"
)

type Tenant struct {
	ID     string `json:"id"`
	Number int    `json:"number"`
	Name   string `json:"name"`
}

type TenantSummary struct {
	ID         string `json:"id"`
	Number     int    `json:"number"`
	Name       string `json:"name"`
	Members    int    `json:"members"`
	Extensions int    `json:"extensions"`
}

type Membership struct {
	TenantID     string `json:"tenantId"`
	TenantName   string `json:"tenantName"`
	TenantNumber int    `json:"tenantNumber"`
	Role         string `json:"role"`
}

var (
	ErrTenantExists      = errors.New("a tenant with this name already exists")
	ErrTenantInUse       = errors.New("tenant cannot be deleted while it is the default tenant or has extensions or trunks")
	ErrTenantName        = errors.New("tenant name must be between 1 and 80 characters")
	ErrTenantLimit       = errors.New("no tenant numbers are left")
	ErrLastPlatformAdmin = errors.New("the last platform admin cannot be removed")
)

// systemRoles are created in every new tenant. They match what migrations
// 006-010 gave tenant 1, without the platform-only system.state.view.
var systemRoles = func() []Role {
	administration := []string{"calls.register_extension", "calls.make_call", "calls.history.view", "users.manage", "extensions.manage", "dialplans.manage", "trunks.manage", "system.roles.manage"}
	phone := []string{"calls.register_extension", "calls.make_call", "calls.history.view"}
	return []Role{
		{Name: "owner", Description: "Full system access", Permissions: administration},
		{Name: "admin", Description: "System administration", Permissions: administration},
		{Name: "supervisor", Description: "Call desk supervision", Permissions: phone},
		{Name: "agent", Description: "Phone-only access", Permissions: phone},
	}
}()

// Memberships lists the tenants an active account belongs to, by tenant number.
func (r *Repository) Memberships(ctx context.Context, userID string) ([]Membership, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT t.id::text,t.name,t.number,m.role FROM tenant_memberships m JOIN tenants t ON t.id=m.tenant_id JOIN users u ON u.id=m.user_id WHERE u.id=$1::uuid AND u.active=TRUE ORDER BY t.number`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Membership, 0)
	for rows.Next() {
		var m Membership
		if err := rows.Scan(&m.TenantID, &m.TenantName, &m.TenantNumber, &m.Role); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// TenantByID returns sql.ErrNoRows for an unknown or malformed ID.
func (r *Repository) TenantByID(ctx context.Context, id string) (Tenant, error) {
	var t Tenant
	err := r.db.QueryRowContext(ctx, `SELECT id::text,number,name FROM tenants WHERE id=$1::uuid`, id).Scan(&t.ID, &t.Number, &t.Name)
	return t, noRowsForBadID(err)
}

func (r *Repository) ListTenants(ctx context.Context) ([]TenantSummary, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT t.id::text,t.number,t.name,(SELECT count(*) FROM tenant_memberships m JOIN users u ON u.id=m.user_id WHERE m.tenant_id=t.id AND u.active=TRUE),(SELECT count(*) FROM extensions e WHERE e.tenant_id=t.id) FROM tenants t ORDER BY t.number`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TenantSummary, 0)
	for rows.Next() {
		var t TenantSummary
		if err := rows.Scan(&t.ID, &t.Number, &t.Name, &t.Members, &t.Extensions); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CreateTenant takes the lowest free tenant number and seeds the system roles.
func (r *Repository) CreateTenant(ctx context.Context, name string) (Tenant, error) {
	name, err := tenantName(name)
	if err != nil {
		return Tenant{}, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return Tenant{}, err
	}
	defer tx.Rollback()
	// Serialises number allocation; reads are not blocked.
	if _, err = tx.ExecContext(ctx, `LOCK TABLE tenants IN EXCLUSIVE MODE`); err != nil {
		return Tenant{}, err
	}
	var t Tenant
	err = tx.QueryRowContext(ctx, `INSERT INTO tenants(number,name) SELECT n,$1 FROM generate_series(1,999) n WHERE NOT EXISTS(SELECT 1 FROM tenants WHERE number=n) ORDER BY n LIMIT 1 RETURNING id::text,number,name`, name).Scan(&t.ID, &t.Number, &t.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return Tenant{}, ErrTenantLimit
	}
	if isPQ(err, "23505") {
		return Tenant{}, ErrTenantExists
	}
	if err != nil {
		return Tenant{}, err
	}
	for _, role := range systemRoles {
		if _, err = tx.ExecContext(ctx, `INSERT INTO roles(tenant_id,name,description,system_role) VALUES($1::uuid,$2,$3,TRUE)`, t.ID, role.Name, role.Description); err != nil {
			return Tenant{}, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO role_permissions(tenant_id,role_name,permission) SELECT $1::uuid,$2,unnest($3::text[])`, t.ID, role.Name, pq.Array(role.Permissions)); err != nil {
			return Tenant{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return Tenant{}, err
	}
	return t, nil
}

func (r *Repository) RenameTenant(ctx context.Context, id, name string) error {
	name, err := tenantName(name)
	if err != nil {
		return err
	}
	result, err := r.db.ExecContext(ctx, `UPDATE tenants SET name=$2 WHERE id=$1::uuid`, id, name)
	if isPQ(err, "23505") {
		return ErrTenantExists
	}
	if err != nil {
		return noRowsForBadID(err)
	}
	return requireRow(result)
}

// DeleteTenant removes an empty tenant with its roles, memberships, contacts,
// call history, dialplan and invites. Accounts are kept.
//
// beforeCommit runs with the tenant locked and already found deletable, to
// remove what lives outside this database. An error from it keeps the tenant.
func (r *Repository) DeleteTenant(ctx context.Context, id string, beforeCommit ...func(number int) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The row lock stops extensions or trunks being added until commit.
	var number int
	if err = tx.QueryRowContext(ctx, `SELECT number FROM tenants WHERE id=$1::uuid FOR UPDATE`, id).Scan(&number); err != nil {
		return noRowsForBadID(err)
	}
	var inUse bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM extensions WHERE tenant_id=$1::uuid) OR EXISTS(SELECT 1 FROM sip_trunks WHERE tenant_id=$1::uuid)`, id).Scan(&inUse); err != nil {
		return err
	}
	if number == 1 || inUse {
		return ErrTenantInUse
	}
	for _, query := range []string{
		// Routes restrict deleting their context, so they go first.
		`DELETE FROM dialplan_routes WHERE context IN (SELECT name FROM dialplan_contexts WHERE tenant_id=$1::uuid)`,
		`DELETE FROM invites i WHERE EXISTS(SELECT 1 FROM invite_tenants t WHERE t.invite_id=i.id AND t.tenant_id=$1::uuid) AND NOT EXISTS(SELECT 1 FROM invite_tenants t WHERE t.invite_id=i.id AND t.tenant_id<>$1::uuid)`,
		`DELETE FROM tenants WHERE id=$1::uuid`,
	} {
		if _, err = tx.ExecContext(ctx, query, id); err != nil {
			return err
		}
	}
	for _, hook := range beforeCommit {
		if err := hook(number); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// IsPlatformAdmin is false for unknown and inactive accounts.
func (r *Repository) IsPlatformAdmin(ctx context.Context, userID string) (bool, error) {
	var admin bool
	err := r.db.QueryRowContext(ctx, `SELECT platform_admin FROM users WHERE id=$1::uuid AND active=TRUE`, userID).Scan(&admin)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return admin, err
}

func (r *Repository) SetPlatformAdmin(ctx context.Context, userID string, admin bool) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !admin {
		count, isAdmin, err := lockPlatformAdmins(ctx, tx, userID)
		if err != nil {
			return err
		}
		if isAdmin && count == 1 {
			return ErrLastPlatformAdmin
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE users SET platform_admin=$2,updated_at=now() WHERE id=$1::uuid AND active=TRUE`, userID, admin)
	if err != nil {
		return noRowsForBadID(err)
	}
	if err = requireRow(result); err != nil {
		return err
	}
	if !admin {
		// Where their own role lacks a phone permission, they had it as an admin.
		if err = r.membersLosingPhones(ctx, tx, `SELECT user_id::text,tenant_id::text FROM tenant_memberships m WHERE user_id=$1::uuid AND role NOT IN ('owner','admin')
			AND (SELECT count(*) FROM role_permissions p WHERE p.tenant_id=m.tenant_id AND p.role_name=m.role AND p.permission=ANY($2))<cardinality($2::text[]) ORDER BY tenant_id`, userID, pq.Array(phonePermissions)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// lockPlatformAdmins counts the platform admins and reports whether userID is
// one. Locking them all makes concurrent demotions and deletions take turns, so
// they cannot each count the other and leave none.
func lockPlatformAdmins(ctx context.Context, tx *sql.Tx, userID string) (count int, isAdmin bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(bool_or(id=$1::uuid),FALSE) FROM (SELECT id FROM users WHERE platform_admin AND active ORDER BY id FOR UPDATE) admins`, userID).Scan(&count, &isAdmin)
	return count, isAdmin, noRowsForBadID(err)
}

func tenantName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 80 {
		return "", ErrTenantName
	}
	return name, nil
}

func isPQ(err error, code pq.ErrorCode) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == code
}

// noRowsForBadID treats an ID that is not a UUID like one that matches nothing.
func noRowsForBadID(err error) error {
	if isPQ(err, "22P02") {
		return sql.ErrNoRows
	}
	return err
}

func requireRow(result sql.Result) error {
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return err
}

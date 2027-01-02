package extensions

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/lib/pq"
	"golang.org/x/crypto/bcrypt"
)

type Extension struct {
	ID                string `json:"id"`
	Number            string `json:"number"`
	Name              string `json:"name"`
	ProvisioningState string `json:"provisioningState"`
	SoftphoneEnabled  bool   `json:"softphoneEnabled"`
	ExternalSIP       bool   `json:"externalSipEnabled"`
	OutsideCalls      bool   `json:"outsideCallsEnabled"`
}

// extensionColumns are what scanExtension reads, from the extensions table as e.
const extensionColumns = `e.id::text,e.extension,e.display_name,e.provisioning_state,e.softphone_enabled,e.sip_enabled,e.outside_calls_enabled`

func scanExtension(row interface{ Scan(...any) error }, e *Extension, more ...any) error {
	return row.Scan(append([]any{&e.ID, &e.Number, &e.Name, &e.ProvisioningState, &e.SoftphoneEnabled, &e.ExternalSIP, &e.OutsideCalls}, more...)...)
}

type SIPTrunk struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Provider          string `json:"provider"`
	SIPDomain         string `json:"sipDomain"`
	OutboundProxy     string `json:"outboundProxy"`
	AuthType          string `json:"authType"`
	AuthUsername      string `json:"authUsername,omitempty"`
	HasCredentials    bool   `json:"hasCredentials"`
	Enabled           bool   `json:"enabled"`
	ProvisioningState string `json:"provisioningState"`
	// InboundNumber is where a PSTN gateway line's incoming calls ring; empty for other trunks.
	InboundNumber string `json:"inboundNumber,omitempty"`
	// GatewayID and Port are the PSTN gateway and the port a line sits on.
	GatewayID string `json:"gatewayId,omitempty"`
	Port      int    `json:"port,omitempty"`
}

type ProvisioningData struct {
	ExtensionID string
	Extension   string
	EndpointID  string
	Username    string
	Ciphertext  []byte
	// The devices that are switched on; ExternalCiphertext is the password of
	// the external SIP account.
	Softphone          bool
	External           bool
	ExternalCiphertext []byte
}

type SoftphoneCredential struct {
	Username   string
	Ciphertext []byte
}

type User struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
	Role  string `json:"role"`
}

type Role struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	SystemRole  bool     `json:"systemRole"`
	Permissions []string `json:"permissions"`
}

// AvailablePermissions are the permissions a tenant role can grant. Platform
// rights such as system.state.view are not among them.
var AvailablePermissions = []string{"calls.register_extension", "calls.make_call", "calls.history.view", "users.manage", "extensions.manage", "dialplans.manage", "trunks.manage", "system.roles.manage", "queues.manage", "sounds.manage"}
var ErrRoleExists = errors.New("role already exists")
var ErrSystemRole = errors.New("system roles cannot be changed")
var ErrRoleInUse = errors.New("role is assigned to a user")

func (r *Repository) ListRoles(ctx context.Context, tenantID string) ([]Role, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT r.name,r.description,r.system_role,COALESCE(array_agg(p.permission ORDER BY p.permission) FILTER (WHERE p.permission IS NOT NULL),'{}') FROM roles r LEFT JOIN role_permissions p ON p.tenant_id=r.tenant_id AND p.role_name=r.name WHERE r.tenant_id=$1::uuid GROUP BY r.tenant_id,r.name ORDER BY r.name`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Role, 0)
	for rows.Next() {
		var role Role
		var permissions pq.StringArray
		if err := rows.Scan(&role.Name, &role.Description, &role.SystemRole, &permissions); err != nil {
			return nil, err
		}
		role.Permissions = permissions
		if role.Permissions == nil {
			role.Permissions = []string{}
		}
		out = append(out, role)
	}
	return out, rows.Err()
}

func (r *Repository) CreateRole(ctx context.Context, tenantID, name, description string, permissions []string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existingSystem bool
	err = tx.QueryRowContext(ctx, `SELECT system_role FROM roles WHERE tenant_id=$1::uuid AND lower(name)=lower($2)`, tenantID, name).Scan(&existingSystem)
	if err == nil {
		if existingSystem {
			return ErrSystemRole
		}
		return ErrRoleExists
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO roles(tenant_id,name,description) VALUES($1::uuid,$2,$3)`, tenantID, name, description); err != nil {
		if isPQ(err, "23505") {
			return ErrRoleExists
		}
		return err
	}
	if err = insertRolePermissions(ctx, tx, tenantID, name, permissions); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *Repository) UpdateRole(ctx context.Context, tenantID, name, description string, permissions []string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var systemRole bool
	err = tx.QueryRowContext(ctx, `SELECT system_role FROM roles WHERE tenant_id=$1::uuid AND name=$2 FOR UPDATE`, tenantID, name).Scan(&systemRole)
	if err != nil {
		return err
	}
	if systemRole {
		return ErrSystemRole
	}
	had, err := rolePhonePermissions(ctx, tx, tenantID, name)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE roles SET description=$3,updated_at=now() WHERE tenant_id=$1::uuid AND name=$2`, tenantID, name, description); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM role_permissions WHERE tenant_id=$1::uuid AND role_name=$2`, tenantID, name); err != nil {
		return err
	}
	if err = insertRolePermissions(ctx, tx, tenantID, name, permissions); err != nil {
		return err
	}
	if access := lost(had, permissions); !access.nothing() {
		if err = r.membersLosing(ctx, tx, access, `SELECT m.user_id::text,m.tenant_id::text FROM tenant_memberships m JOIN users u ON u.id=m.user_id WHERE m.tenant_id=$1::uuid AND m.role=$2 AND NOT u.platform_admin ORDER BY m.user_id`, tenantID, name); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func insertRolePermissions(ctx context.Context, tx *sql.Tx, tenantID, name string, permissions []string) error {
	seen := make(map[string]struct{}, len(permissions))
	for _, permission := range permissions {
		if _, ok := seen[permission]; ok {
			continue
		}
		seen[permission] = struct{}{}
		if _, err := tx.ExecContext(ctx, `INSERT INTO role_permissions(tenant_id,role_name,permission) VALUES($1::uuid,$2,$3)`, tenantID, name, permission); err != nil {
			return err
		}
	}
	return nil
}

// DeleteRole removes a custom role no member holds, along with pending invites
// that grant nothing else.
func (r *Repository) DeleteRole(ctx context.Context, tenantID, name string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var systemRole bool
	if err = tx.QueryRowContext(ctx, `SELECT system_role FROM roles WHERE tenant_id=$1::uuid AND name=$2 FOR UPDATE`, tenantID, name).Scan(&systemRole); err != nil {
		return err
	}
	if systemRole {
		return ErrSystemRole
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM invites i WHERE EXISTS(SELECT 1 FROM invite_tenants t WHERE t.invite_id=i.id AND t.tenant_id=$1::uuid AND t.role=$2) AND NOT EXISTS(SELECT 1 FROM invite_tenants t WHERE t.invite_id=i.id AND (t.tenant_id<>$1::uuid OR t.role<>$2))`, tenantID, name); err != nil {
		return err
	}
	// The membership foreign key refuses a role that is still held.
	_, err = tx.ExecContext(ctx, `DELETE FROM roles WHERE tenant_id=$1::uuid AND name=$2`, tenantID, name)
	if isPQ(err, "23503") {
		return ErrRoleInUse
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (r *Repository) HasPermission(ctx context.Context, tenantID, role, permission string) (bool, error) {
	var ok bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM role_permissions WHERE tenant_id=$1::uuid AND role_name=$2 AND permission=$3)`, tenantID, role, permission).Scan(&ok)
	return ok, err
}

func (r *Repository) PermissionsForRole(ctx context.Context, tenantID, role string) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT permission FROM role_permissions WHERE tenant_id=$1::uuid AND role_name=$2 ORDER BY permission`, tenantID, role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var permission string
		if err := rows.Scan(&permission); err != nil {
			return nil, err
		}
		out = append(out, permission)
	}
	return out, rows.Err()
}

var ErrOIDCUserNotLinked = errors.New("Keycloak identity cannot be linked to an EchoPBX account")

type Repository struct {
	db     *sql.DB
	revoke Revoker
}

func New(cfg config.Config) (*Repository, error) {
	if cfg.Database.Host == "" {
		return nil, nil
	}
	u := &url.URL{Scheme: "postgres", User: url.UserPassword(cfg.Database.User, cfg.Database.Password), Host: net.JoinHostPort(cfg.Database.Host, strconv.Itoa(cfg.Database.Port)), Path: cfg.Database.Name}
	q := url.Values{}
	q.Set("sslmode", cfg.Database.SSLMode)
	q.Set("connect_timeout", "3")
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	return &Repository{db: db}, nil
}

func (r *Repository) Close() error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.Close()
}

func (r *Repository) ListForUser(ctx context.Context, tenantID, userID string) ([]Extension, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+extensionColumns+` FROM extensions e JOIN user_extensions ue ON ue.tenant_id=e.tenant_id AND ue.extension_id=e.id JOIN users u ON u.id=ue.user_id WHERE e.tenant_id=$1::uuid AND u.id=$2::uuid AND u.active=TRUE AND e.enabled=TRUE ORDER BY e.extension`, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Extension, 0)
	for rows.Next() {
		var e Extension
		if err := scanExtension(rows, &e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (r *Repository) ListProvisionedForUser(ctx context.Context, tenantID, userID string) ([]Extension, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+extensionColumns+` FROM extensions e JOIN user_extensions ue ON ue.tenant_id=e.tenant_id AND ue.extension_id=e.id JOIN users u ON u.id=ue.user_id WHERE e.tenant_id=$1::uuid AND u.id=$2::uuid AND u.active=TRUE AND e.enabled=TRUE AND e.provisioning_state='active' ORDER BY e.extension`, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Extension, 0)
	for rows.Next() {
		var e Extension
		if err := scanExtension(rows, &e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// AssignedForUser returns one extension only if it is assigned to the user and
// its softphone can be used.
func (r *Repository) AssignedForUser(ctx context.Context, tenantID, userID, extensionID string) (Extension, error) {
	var e Extension
	err := scanExtension(r.db.QueryRowContext(ctx, `SELECT `+extensionColumns+` FROM extensions e JOIN user_extensions ue ON ue.tenant_id=e.tenant_id AND ue.extension_id=e.id JOIN users u ON u.id=ue.user_id WHERE e.tenant_id=$1::uuid AND u.id=$2::uuid AND u.active=TRUE AND e.id=$3::uuid AND e.enabled=TRUE AND e.softphone_enabled=TRUE AND e.provisioning_state='active'`, tenantID, userID, extensionID), &e)
	return e, err
}

func (r *Repository) ListEnabled(ctx context.Context, tenantID string) ([]Extension, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+extensionColumns+` FROM extensions e WHERE tenant_id=$1::uuid AND enabled=TRUE ORDER BY extension`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Extension, 0)
	for rows.Next() {
		var e Extension
		if err := scanExtension(rows, &e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// CreateExtension derives the Asterisk endpoint ID from the tenant number.
// Tenant 1 keeps echopbx_<number>; the others are echopbx_t<NNN>_<number>.
func (r *Repository) CreateExtension(ctx context.Context, tenantID, number, name string, passwordCiphertext []byte) (Extension, error) {
	var e Extension
	err := scanExtension(r.db.QueryRowContext(ctx, `INSERT INTO extensions AS e(tenant_id,extension,display_name,sip_endpoint_id,sip_auth_username,sip_password_ciphertext,provisioning_state) SELECT t.id,$2,$3,p.endpoint,p.endpoint,$4,'pending' FROM tenants t CROSS JOIN LATERAL (SELECT CASE WHEN t.number=1 THEN 'echopbx_' ELSE 'echopbx_t' || lpad(t.number::text,3,'0') || '_' END || $2 AS endpoint) p WHERE t.id=$1::uuid RETURNING `+extensionColumns, tenantID, number, name, passwordCiphertext), &e)
	return e, err
}

func (r *Repository) ProvisioningData(ctx context.Context, tenantID, extensionID string) (ProvisioningData, error) {
	var data ProvisioningData
	err := r.db.QueryRowContext(ctx, `SELECT id::text,extension,sip_endpoint_id,sip_auth_username,sip_password_ciphertext,softphone_enabled,sip_enabled,sip_password_external_ciphertext FROM extensions WHERE tenant_id=$1::uuid AND id=$2::uuid AND enabled=TRUE`, tenantID, extensionID).Scan(&data.ExtensionID, &data.Extension, &data.EndpointID, &data.Username, &data.Ciphertext, &data.Softphone, &data.External, &data.ExternalCiphertext)
	return data, err
}

// ExtensionChange is what an administrator may change; nil leaves a value alone.
type ExtensionChange struct {
	Name             *string
	SoftphoneEnabled *bool
	ExternalSIP      *bool
	OutsideCalls     *bool
	// ExternalCiphertext becomes the external password if the account is on and
	// has none. Switching the account off discards its password.
	ExternalCiphertext []byte
}

func (r *Repository) UpdateExtension(ctx context.Context, tenantID, extensionID string, change ExtensionChange) (Extension, error) {
	var e Extension
	err := scanExtension(r.db.QueryRowContext(ctx, `UPDATE extensions e SET display_name=COALESCE($3,display_name),
		softphone_enabled=COALESCE($4,softphone_enabled), sip_enabled=COALESCE($5,sip_enabled), outside_calls_enabled=COALESCE($7,outside_calls_enabled),
		sip_password_external_ciphertext=CASE WHEN COALESCE($5,sip_enabled) THEN COALESCE(sip_password_external_ciphertext,$6) END,
		updated_at=now() WHERE tenant_id=$1::uuid AND id=$2::uuid AND enabled=TRUE RETURNING `+extensionColumns,
		tenantID, extensionID, change.Name, change.SoftphoneEnabled, change.ExternalSIP, nullableBytes(change.ExternalCiphertext), change.OutsideCalls), &e)
	return e, err
}

// ExternalAccount reads an extension for its external SIP account, and whether
// the user is assigned to it.
func (r *Repository) ExternalAccount(ctx context.Context, tenantID, userID, extensionID string) (e Extension, endpointID string, assigned bool, err error) {
	err = scanExtension(r.db.QueryRowContext(ctx, `SELECT `+extensionColumns+`,e.sip_endpoint_id,
		EXISTS(SELECT 1 FROM user_extensions ue JOIN users u ON u.id=ue.user_id AND u.active=TRUE WHERE ue.tenant_id=e.tenant_id AND ue.extension_id=e.id AND u.id=$3::uuid)
		FROM extensions e WHERE e.tenant_id=$1::uuid AND e.id=$2::uuid AND e.enabled=TRUE`, tenantID, extensionID, userID), &e, &endpointID, &assigned)
	return e, endpointID, assigned, err
}

// RecordExternalIssue notes who was given the current external password, or
// nobody when userID is empty. Call it once Asterisk holds that password.
func (r *Repository) RecordExternalIssue(ctx context.Context, tenantID, extensionID, userID string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE extensions SET sip_password_external_issued_to=NULLIF($3,'')::uuid,updated_at=now() WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, extensionID, userID)
	return err
}

// SetExternalPassword replaces the password of a switched-on external account.
func (r *Repository) SetExternalPassword(ctx context.Context, tenantID, extensionID string, ciphertext []byte) error {
	result, err := r.db.ExecContext(ctx, `UPDATE extensions SET sip_password_external_ciphertext=$3,updated_at=now() WHERE tenant_id=$1::uuid AND id=$2::uuid AND enabled=TRUE AND sip_enabled=TRUE`, tenantID, extensionID, ciphertext)
	if err != nil {
		return err
	}
	return requireRow(result)
}

// EndpointDevices says which devices of the extension with this endpoint id are
// switched on. An unknown id counts as a plain softphone.
func (r *Repository) EndpointDevices(ctx context.Context, tenantID, endpointID string) (softphone, external bool, err error) {
	err = r.db.QueryRowContext(ctx, `SELECT softphone_enabled,sip_enabled FROM extensions WHERE tenant_id=$1::uuid AND sip_endpoint_id=$2 AND enabled=TRUE`, tenantID, endpointID).Scan(&softphone, &external)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	return softphone, external, err
}

func (r *Repository) DeleteExtension(ctx context.Context, tenantID, extensionID string) (bool, error) {
	result, err := r.db.ExecContext(ctx, `DELETE FROM extensions WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, extensionID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (r *Repository) ProvisioningState(ctx context.Context, tenantID, extensionID string) (string, error) {
	var state string
	err := r.db.QueryRowContext(ctx, `SELECT provisioning_state FROM extensions WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, extensionID).Scan(&state)
	return state, err
}

func (r *Repository) SetProvisioningState(ctx context.Context, tenantID, extensionID, state string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE extensions SET provisioning_state=$3,updated_at=now() WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, extensionID, state)
	return err
}

func (r *Repository) AssignedSoftphoneCredential(ctx context.Context, tenantID, userID, extensionID string) (Extension, SoftphoneCredential, error) {
	var e Extension
	var credential SoftphoneCredential
	err := r.db.QueryRowContext(ctx, `SELECT e.id::text,e.extension,e.display_name,e.provisioning_state,e.softphone_enabled,e.sip_enabled,e.sip_auth_username,e.sip_password_ciphertext FROM extensions e JOIN user_extensions ue ON ue.tenant_id=e.tenant_id AND ue.extension_id=e.id JOIN users u ON u.id=ue.user_id WHERE e.tenant_id=$1::uuid AND u.id=$2::uuid AND u.active=TRUE AND e.id=$3::uuid AND e.enabled=TRUE AND e.softphone_enabled=TRUE AND e.provisioning_state='active' AND e.sip_password_ciphertext IS NOT NULL`, tenantID, userID, extensionID).Scan(&e.ID, &e.Number, &e.Name, &e.ProvisioningState, &e.SoftphoneEnabled, &e.ExternalSIP, &credential.Username, &credential.Ciphertext)
	return e, credential, err
}

func (r *Repository) ListSIPTrunks(ctx context.Context, tenantID string) ([]SIPTrunk, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id::text,name,provider,sip_domain,outbound_proxy,auth_type,auth_username,secret_ciphertext IS NOT NULL,enabled,provisioning_state,inbound_number,COALESCE(gateway_id::text,''),COALESCE(port,0) FROM sip_trunks WHERE tenant_id=$1::uuid ORDER BY name`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SIPTrunk, 0)
	for rows.Next() {
		var trunk SIPTrunk
		if err := rows.Scan(&trunk.ID, &trunk.Name, &trunk.Provider, &trunk.SIPDomain, &trunk.OutboundProxy, &trunk.AuthType, &trunk.AuthUsername, &trunk.HasCredentials, &trunk.Enabled, &trunk.ProvisioningState, &trunk.InboundNumber, &trunk.GatewayID, &trunk.Port); err != nil {
			return nil, err
		}
		out = append(out, trunk)
	}
	return out, rows.Err()
}

func (r *Repository) CreateSIPTrunk(ctx context.Context, tenantID string, trunk SIPTrunk, secretCiphertext []byte) (SIPTrunk, error) {
	err := r.db.QueryRowContext(ctx, `INSERT INTO sip_trunks(name,provider,sip_domain,outbound_proxy,auth_type,auth_username,secret_ciphertext,inbound_number,tenant_id,gateway_id,port) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::uuid,NULLIF($10,'')::uuid,NULLIF($11,0)) RETURNING id::text,name,provider,sip_domain,outbound_proxy,auth_type,auth_username,secret_ciphertext IS NOT NULL,enabled,provisioning_state,inbound_number,COALESCE(gateway_id::text,''),COALESCE(port,0)`, trunk.Name, trunk.Provider, trunk.SIPDomain, trunk.OutboundProxy, trunk.AuthType, trunk.AuthUsername, nullableBytes(secretCiphertext), trunk.InboundNumber, tenantID, trunk.GatewayID, trunk.Port).Scan(&trunk.ID, &trunk.Name, &trunk.Provider, &trunk.SIPDomain, &trunk.OutboundProxy, &trunk.AuthType, &trunk.AuthUsername, &trunk.HasCredentials, &trunk.Enabled, &trunk.ProvisioningState, &trunk.InboundNumber, &trunk.GatewayID, &trunk.Port)
	return trunk, err
}

func (r *Repository) UpdateSIPTrunk(ctx context.Context, tenantID string, trunk SIPTrunk, secretCiphertext []byte, replaceSecret bool) (bool, error) {
	var result sql.Result
	var err error
	if trunk.AuthType == "ip_acl" {
		result, err = r.db.ExecContext(ctx, `UPDATE sip_trunks SET name=$2,provider=$3,sip_domain=$4,outbound_proxy=$5,auth_type=$6,auth_username='',secret_ciphertext=NULL,updated_at=now() WHERE id=$1::uuid AND tenant_id=$7::uuid`, trunk.ID, trunk.Name, trunk.Provider, trunk.SIPDomain, trunk.OutboundProxy, trunk.AuthType, tenantID)
	} else if replaceSecret {
		result, err = r.db.ExecContext(ctx, `UPDATE sip_trunks SET name=$2,provider=$3,sip_domain=$4,outbound_proxy=$5,auth_type=$6,auth_username=$7,secret_ciphertext=$8,updated_at=now() WHERE id=$1::uuid AND tenant_id=$9::uuid`, trunk.ID, trunk.Name, trunk.Provider, trunk.SIPDomain, trunk.OutboundProxy, trunk.AuthType, trunk.AuthUsername, nullableBytes(secretCiphertext), tenantID)
	} else {
		result, err = r.db.ExecContext(ctx, `UPDATE sip_trunks SET name=$2,provider=$3,sip_domain=$4,outbound_proxy=$5,auth_type=$6,auth_username=$7,updated_at=now() WHERE id=$1::uuid AND tenant_id=$8::uuid AND secret_ciphertext IS NOT NULL`, trunk.ID, trunk.Name, trunk.Provider, trunk.SIPDomain, trunk.OutboundProxy, trunk.AuthType, trunk.AuthUsername, tenantID)
	}
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (r *Repository) DeleteSIPTrunk(ctx context.Context, tenantID, trunkID string) (bool, error) {
	result, err := r.db.ExecContext(ctx, `DELETE FROM sip_trunks WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, trunkID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func nullableBytes(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return value
}

// Assign grants a member access to one of the tenant's enabled extensions. It
// deliberately stores no SIP password. It returns sql.ErrNoRows when the user is
// not a member or the extension is not the tenant's, and false when the
// assignment already exists.
func (r *Repository) Assign(ctx context.Context, tenantID, userID, extensionID, actorID string) (bool, error) {
	var found, created bool
	err := r.db.QueryRowContext(ctx, `WITH target AS (
			SELECT m.tenant_id,m.user_id,e.id AS extension_id FROM tenant_memberships m
			JOIN users u ON u.id=m.user_id AND u.active=TRUE
			JOIN extensions e ON e.tenant_id=m.tenant_id AND e.enabled=TRUE
			WHERE m.tenant_id=$1::uuid AND m.user_id=$2::uuid AND e.id=$3::uuid
		), added AS (
			INSERT INTO user_extensions(tenant_id,user_id,extension_id,assigned_by)
			SELECT tenant_id,user_id,extension_id,$4::uuid FROM target
			ON CONFLICT(user_id,extension_id) DO NOTHING RETURNING 1
		) SELECT EXISTS(SELECT 1 FROM target),EXISTS(SELECT 1 FROM added)`, tenantID, userID, extensionID, actorID).Scan(&found, &created)
	if err == nil && !found {
		err = sql.ErrNoRows
	}
	return created, err
}

// Unassign removes a member's access to an extension and revokes its
// credentials. It returns false when there was no assignment.
func (r *Repository) Unassign(ctx context.Context, tenantID, userID, extensionID string) (bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := r.revokeLost(ctx, tx, userID, tenantID, extensionID, lostAccess{assigned: true}); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM user_extensions WHERE tenant_id=$1::uuid AND user_id=$2::uuid AND extension_id=$3::uuid`, tenantID, userID, extensionID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	return true, tx.Commit()
}

func (r *Repository) Authenticate(ctx context.Context, email, password string) (User, bool, error) {
	var u User
	var hash string
	err := r.db.QueryRowContext(ctx, `SELECT id::text,email,display_name,role,password_hash FROM users WHERE lower(email)=lower($1) AND active=TRUE`, strings.TrimSpace(email)).Scan(&u.ID, &u.Email, &u.Name, &u.Role, &hash)
	if err == sql.ErrNoRows {
		return User{}, false, nil
	}
	if err != nil {
		return User{}, false, err
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return User{}, false, nil
	}
	return u, true, nil
}

func (r *Repository) CreateSession(ctx context.Context, userID, oidcIDToken string) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(token))
	// The ID token stays in the browser cookie until migration 005 adds
	// auth_sessions.oidc_id_token. Inserting that column now fails the
	// statement, and PostgreSQL will not continue after the error.
	_ = oidcIDToken
	_, err := r.db.ExecContext(ctx, `INSERT INTO auth_sessions(token_hash,user_id,expires_at) VALUES($1,$2::uuid,$3)`, sum[:], userID, time.Now().Add(8*time.Hour))
	if err != nil {
		return "", err
	}
	return token, nil
}

func (r *Repository) OIDCLogoutHint(ctx context.Context, token string) (string, error) {
	sum := sha256.Sum256([]byte(token))
	var hint sql.NullString
	err := r.db.QueryRowContext(ctx, `SELECT oidc_id_token FROM auth_sessions WHERE token_hash=$1 AND expires_at>now()`, sum[:]).Scan(&hint)
	if err == sql.ErrNoRows || isUndefinedColumn(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return hint.String, nil
}

func isUndefinedColumn(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "42703"
}

func (r *Repository) UserForSession(ctx context.Context, token string) (User, error) {
	sum := sha256.Sum256([]byte(token))
	var u User
	err := r.db.QueryRowContext(ctx, `SELECT u.id::text,u.email,u.display_name,u.role FROM auth_sessions s JOIN users u ON u.id=s.user_id WHERE s.token_hash=$1 AND s.expires_at>now() AND u.active=TRUE`, sum[:]).Scan(&u.ID, &u.Email, &u.Name, &u.Role)
	return u, err
}

// oidcUsersHaveNoLocalPassword is stored for accounts created from Keycloak.
// It is not a bcrypt hash, so password sign-in cannot succeed for them.
const oidcUsersHaveNoLocalPassword = "!"

// LinkOIDCIdentity binds a verified Keycloak identity to EchoPBX. An existing
// active user with the same email is linked. Otherwise the first sign-in
// creates an account with no tenant membership. Roles stay local and is never taken from Keycloak.
// An email already linked to a different subject is rejected.
func (r *Repository) LinkOIDCIdentity(ctx context.Context, subject, email, name string, emailVerified bool) (User, error) {
	subject = strings.TrimSpace(subject)
	email = strings.ToLower(strings.TrimSpace(email))
	name = strings.TrimSpace(name)
	if subject == "" || email == "" || !emailVerified {
		return User{}, ErrOIDCUserNotLinked
	}
	if name == "" {
		name = email
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, err
	}
	defer tx.Rollback()

	var u User
	err = tx.QueryRowContext(ctx, `SELECT id::text,email,display_name,role FROM users WHERE oidc_subject=$1 AND active=TRUE FOR UPDATE`, subject).Scan(&u.ID, &u.Email, &u.Name, &u.Role)
	if err == nil {
		if err = tx.Commit(); err != nil {
			return User{}, err
		}
		return u, nil
	}
	if err != sql.ErrNoRows {
		return User{}, err
	}

	var existingSubject sql.NullString
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT id::text,email,display_name,role,oidc_subject,active FROM users WHERE lower(email)=lower($1) FOR UPDATE`, email).Scan(&u.ID, &u.Email, &u.Name, &u.Role, &existingSubject, &active)
	if err == nil {
		if !active || (existingSubject.Valid && existingSubject.String != "" && existingSubject.String != subject) {
			return User{}, ErrOIDCUserNotLinked
		}
		if !existingSubject.Valid || existingSubject.String == "" {
			err = tx.QueryRowContext(ctx, `UPDATE users SET oidc_subject=$2,updated_at=now() WHERE id=$1::uuid AND active=TRUE AND oidc_subject IS NULL RETURNING id::text,email,display_name,role`, u.ID, subject).Scan(&u.ID, &u.Email, &u.Name, &u.Role)
			if err != nil {
				return User{}, err
			}
		}
		if strings.TrimSpace(u.Name) == "" {
			u.Name = name
		}
		if err = tx.Commit(); err != nil {
			return User{}, err
		}
		return u, nil
	}
	if err != sql.ErrNoRows {
		return User{}, err
	}

	err = tx.QueryRowContext(ctx, `INSERT INTO users(email,display_name,password_hash,role,oidc_subject) VALUES($1,$2,$3,'agent',$4) RETURNING id::text,email,display_name,role`, email, name, oidcUsersHaveNoLocalPassword, subject).Scan(&u.ID, &u.Email, &u.Name, &u.Role)
	if err != nil {
		var pqErr *pq.Error
		if !errors.As(err, &pqErr) || pqErr.Code != "23505" {
			return User{}, err
		}
		// The transaction is aborted after the unique violation. Read the row
		// the competing sign-in committed.
		_ = tx.Rollback()
		err = r.db.QueryRowContext(ctx, `SELECT id::text,email,display_name,role FROM users WHERE oidc_subject=$1 AND active=TRUE`, subject).Scan(&u.ID, &u.Email, &u.Name, &u.Role)
		if err == sql.ErrNoRows {
			return User{}, ErrOIDCUserNotLinked
		}
		return u, err
	}
	if err = tx.Commit(); err != nil {
		return User{}, err
	}
	return u, nil
}

func (r *Repository) DeleteSession(ctx context.Context, token string) error {
	sum := sha256.Sum256([]byte(token))
	_, err := r.db.ExecContext(ctx, `DELETE FROM auth_sessions WHERE token_hash=$1`, sum[:])
	return err
}

// BootstrapOwner creates the first account exactly once: a platform admin who
// owns tenant 1. It is intended for the
// one-shot bootstrap command after migrations, never for a network endpoint.
func (r *Repository) BootstrapOwner(ctx context.Context, email, name, password string) (User, error) {
	if len(password) < 12 || len(password) > 72 {
		return User{}, errors.New("password must be between 12 and 72 bytes")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return User{}, err
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return User{}, err
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&count); err != nil {
		return User{}, err
	}
	if count != 0 {
		return User{}, errors.New("bootstrap is only allowed when no users exist")
	}
	var user User
	err = tx.QueryRowContext(ctx, `INSERT INTO users(email,display_name,password_hash,role,platform_admin) VALUES(lower($1),$2,$3,'owner',TRUE) RETURNING id::text,email,display_name,role`, strings.TrimSpace(email), strings.TrimSpace(name), string(hash)).Scan(&user.ID, &user.Email, &user.Name, &user.Role)
	if err != nil {
		return User{}, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO tenant_memberships(tenant_id,user_id,role) SELECT id,$1::uuid,'owner' FROM tenants WHERE number=1`, user.ID)
	if err != nil {
		return User{}, err
	}
	if err := requireRow(result); err != nil {
		return User{}, err
	}
	if err := tx.Commit(); err != nil {
		return User{}, err
	}
	return user, nil
}

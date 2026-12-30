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
}

type ProvisioningData struct {
	ExtensionID string
	Extension   string
	EndpointID  string
	Username    string
	Ciphertext  []byte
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

var AvailablePermissions = []string{"calls.register_extension", "calls.make_call", "calls.history.view", "users.manage", "extensions.manage", "dialplans.manage", "trunks.manage", "system.roles.manage", "system.state.view"}
var ErrRoleExists = errors.New("role already exists")
var ErrSystemRole = errors.New("system roles cannot be changed")
var ErrRoleInUse = errors.New("role is assigned to a user")

func (r *Repository) RoleExists(ctx context.Context, name string) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM roles WHERE name=$1)`, name).Scan(&exists)
	return exists, err
}

func (r *Repository) SetUserRole(ctx context.Context, userID, role string) (bool, error) {
	result, err := r.db.ExecContext(ctx, `UPDATE users SET role=$2,updated_at=now() WHERE id=$1::uuid AND active=TRUE AND EXISTS(SELECT 1 FROM roles WHERE name=$2) AND (lower(role) NOT IN ('owner','admin') OR lower($2) IN ('owner','admin') OR (SELECT count(*) FROM users WHERE active=TRUE AND lower(role) IN ('owner','admin'))>1)`, userID, role)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (r *Repository) ListRoles(ctx context.Context) ([]Role, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT r.name,r.description,r.system_role,COALESCE(array_agg(p.permission) FILTER (WHERE p.permission IS NOT NULL),'{}') FROM roles r LEFT JOIN role_permissions p ON p.role_name=r.name GROUP BY r.name ORDER BY r.name`)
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

func (r *Repository) CreateRole(ctx context.Context, name, description string, permissions []string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existingSystem bool
	err = tx.QueryRowContext(ctx, `SELECT system_role FROM roles WHERE lower(name)=lower($1)`, name).Scan(&existingSystem)
	if err == nil {
		if existingSystem {
			return ErrSystemRole
		}
		return ErrRoleExists
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO roles(name,description) VALUES($1,$2)`, name, description); err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			return ErrRoleExists
		}
		return err
	}
	if err = insertRolePermissions(ctx, tx, name, permissions); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *Repository) UpdateRole(ctx context.Context, name, description string, permissions []string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var systemRole bool
	err = tx.QueryRowContext(ctx, `SELECT system_role FROM roles WHERE name=$1 FOR UPDATE`, name).Scan(&systemRole)
	if err != nil {
		return err
	}
	if systemRole {
		return ErrSystemRole
	}
	result, err := tx.ExecContext(ctx, `UPDATE roles SET description=$2,updated_at=now() WHERE name=$1 AND system_role=FALSE`, name, description)
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated == 0 {
		return sql.ErrNoRows
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM role_permissions WHERE role_name=$1`, name); err != nil {
		return err
	}
	if err = insertRolePermissions(ctx, tx, name, permissions); err != nil {
		return err
	}
	return tx.Commit()
}

func insertRolePermissions(ctx context.Context, tx *sql.Tx, name string, permissions []string) error {
	seen := make(map[string]struct{}, len(permissions))
	for _, permission := range permissions {
		if _, ok := seen[permission]; ok {
			continue
		}
		seen[permission] = struct{}{}
		if _, err := tx.ExecContext(ctx, `INSERT INTO role_permissions(role_name,permission) VALUES($1,$2)`, name, permission); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repository) DeleteRole(ctx context.Context, name string) error {
	var systemRole, assigned bool
	err := r.db.QueryRowContext(ctx, `SELECT system_role, EXISTS(SELECT 1 FROM users WHERE role=roles.name) FROM roles WHERE name=$1`, name).Scan(&systemRole, &assigned)
	if err != nil {
		return err
	}
	if systemRole {
		return ErrSystemRole
	}
	if assigned {
		return ErrRoleInUse
	}
	result, err := r.db.ExecContext(ctx, `DELETE FROM roles WHERE name=$1 AND system_role=FALSE AND NOT EXISTS(SELECT 1 FROM users WHERE role=$1)`, name)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return err
}

func (r *Repository) HasPermission(ctx context.Context, role, permission string) (bool, error) {
	var ok bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM role_permissions WHERE role_name=$1 AND permission=$2)`, role, permission).Scan(&ok)
	return ok, err
}

func (r *Repository) PermissionsForRole(ctx context.Context, role string) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT permission FROM role_permissions WHERE role_name=$1 ORDER BY permission`, role)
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

type Repository struct{ db *sql.DB }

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

func (r *Repository) ListForUser(ctx context.Context, userID string) ([]Extension, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT e.id::text,e.extension,e.display_name,e.provisioning_state FROM extensions e JOIN user_extensions ue ON ue.extension_id=e.id JOIN users u ON u.id=ue.user_id WHERE u.id=$1::uuid AND u.active=TRUE AND e.enabled=TRUE ORDER BY e.extension`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Extension, 0)
	for rows.Next() {
		var e Extension
		if err := rows.Scan(&e.ID, &e.Number, &e.Name, &e.ProvisioningState); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (r *Repository) ListProvisionedForUser(ctx context.Context, userID string) ([]Extension, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT e.id::text,e.extension,e.display_name,e.provisioning_state FROM extensions e JOIN user_extensions ue ON ue.extension_id=e.id JOIN users u ON u.id=ue.user_id WHERE u.id=$1::uuid AND u.active=TRUE AND e.enabled=TRUE AND e.provisioning_state='active' ORDER BY e.extension`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Extension, 0)
	for rows.Next() {
		var e Extension
		if err := rows.Scan(&e.ID, &e.Number, &e.Name, &e.ProvisioningState); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// AssignedForUser returns one enabled extension only if it is assigned to the user.
func (r *Repository) AssignedForUser(ctx context.Context, userID, extensionID string) (Extension, error) {
	var e Extension
	err := r.db.QueryRowContext(ctx, `SELECT e.id::text,e.extension,e.display_name,e.provisioning_state FROM extensions e JOIN user_extensions ue ON ue.extension_id=e.id JOIN users u ON u.id=ue.user_id WHERE u.id=$1::uuid AND u.active=TRUE AND e.id=$2::uuid AND e.enabled=TRUE AND e.provisioning_state='active'`, userID, extensionID).Scan(&e.ID, &e.Number, &e.Name, &e.ProvisioningState)
	return e, err
}

func (r *Repository) ListEnabled(ctx context.Context) ([]Extension, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id::text,extension,display_name,provisioning_state FROM extensions WHERE enabled=TRUE ORDER BY extension`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Extension, 0)
	for rows.Next() {
		var e Extension
		if err := rows.Scan(&e.ID, &e.Number, &e.Name, &e.ProvisioningState); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (r *Repository) CreateExtension(ctx context.Context, number, name, authUsername string, passwordCiphertext []byte) (Extension, error) {
	var e Extension
	err := r.db.QueryRowContext(ctx, `INSERT INTO extensions(extension,display_name,sip_endpoint_id,sip_auth_username,sip_password_ciphertext,provisioning_state) VALUES($1,$2,'echopbx_' || $1,$3,$4,'pending') RETURNING id::text,extension,display_name,provisioning_state`, number, name, authUsername, passwordCiphertext).Scan(&e.ID, &e.Number, &e.Name, &e.ProvisioningState)
	return e, err
}

func (r *Repository) ProvisioningData(ctx context.Context, extensionID string) (ProvisioningData, error) {
	var data ProvisioningData
	err := r.db.QueryRowContext(ctx, `SELECT id::text,extension,sip_endpoint_id,sip_auth_username,sip_password_ciphertext FROM extensions WHERE id=$1::uuid AND enabled=TRUE`, extensionID).Scan(&data.ExtensionID, &data.Extension, &data.EndpointID, &data.Username, &data.Ciphertext)
	return data, err
}

func (r *Repository) ExtensionEndpointID(ctx context.Context, extensionID string) (string, error) {
	var endpointID string
	err := r.db.QueryRowContext(ctx, `SELECT sip_endpoint_id FROM extensions WHERE id=$1::uuid AND enabled=TRUE`, extensionID).Scan(&endpointID)
	return endpointID, err
}

func (r *Repository) RenameExtension(ctx context.Context, extensionID, name string) (Extension, error) {
	var e Extension
	err := r.db.QueryRowContext(ctx, `UPDATE extensions SET display_name=$2, updated_at=now() WHERE id=$1::uuid AND enabled=TRUE RETURNING id::text, extension, display_name, provisioning_state`, extensionID, name).Scan(&e.ID, &e.Number, &e.Name, &e.ProvisioningState)
	return e, err
}

func (r *Repository) DeleteExtension(ctx context.Context, extensionID string) (bool, error) {
	result, err := r.db.ExecContext(ctx, `DELETE FROM extensions WHERE id=$1::uuid`, extensionID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (r *Repository) DeleteUser(ctx context.Context, userID string) (bool, error) {
	result, err := r.db.ExecContext(ctx, `
		DELETE FROM users
		WHERE id=$1::uuid AND active=TRUE
		  AND (lower(role) NOT IN ('owner','admin') OR (SELECT count(*) FROM users WHERE active=TRUE AND lower(role) IN ('owner','admin')) > 1)`, userID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (r *Repository) SetProvisioningState(ctx context.Context, extensionID, state string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE extensions SET provisioning_state=$2,updated_at=now() WHERE id=$1::uuid`, extensionID, state)
	return err
}

func (r *Repository) AssignedSoftphoneCredential(ctx context.Context, userID, extensionID string) (Extension, SoftphoneCredential, error) {
	var e Extension
	var credential SoftphoneCredential
	err := r.db.QueryRowContext(ctx, `SELECT e.id::text,e.extension,e.display_name,e.provisioning_state,e.sip_auth_username,e.sip_password_ciphertext FROM extensions e JOIN user_extensions ue ON ue.extension_id=e.id JOIN users u ON u.id=ue.user_id WHERE u.id=$1::uuid AND u.active=TRUE AND e.id=$2::uuid AND e.enabled=TRUE AND e.provisioning_state='active' AND e.sip_password_ciphertext IS NOT NULL`, userID, extensionID).Scan(&e.ID, &e.Number, &e.Name, &e.ProvisioningState, &credential.Username, &credential.Ciphertext)
	return e, credential, err
}

func (r *Repository) ListSIPTrunks(ctx context.Context) ([]SIPTrunk, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id::text,name,provider,sip_domain,outbound_proxy,auth_type,auth_username,secret_ciphertext IS NOT NULL,enabled,provisioning_state FROM sip_trunks ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SIPTrunk, 0)
	for rows.Next() {
		var trunk SIPTrunk
		if err := rows.Scan(&trunk.ID, &trunk.Name, &trunk.Provider, &trunk.SIPDomain, &trunk.OutboundProxy, &trunk.AuthType, &trunk.AuthUsername, &trunk.HasCredentials, &trunk.Enabled, &trunk.ProvisioningState); err != nil {
			return nil, err
		}
		out = append(out, trunk)
	}
	return out, rows.Err()
}

func (r *Repository) CreateSIPTrunk(ctx context.Context, trunk SIPTrunk, secretCiphertext []byte) (SIPTrunk, error) {
	err := r.db.QueryRowContext(ctx, `INSERT INTO sip_trunks(name,provider,sip_domain,outbound_proxy,auth_type,auth_username,secret_ciphertext) VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id::text,name,provider,sip_domain,outbound_proxy,auth_type,auth_username,secret_ciphertext IS NOT NULL,enabled,provisioning_state`, trunk.Name, trunk.Provider, trunk.SIPDomain, trunk.OutboundProxy, trunk.AuthType, trunk.AuthUsername, nullableBytes(secretCiphertext)).Scan(&trunk.ID, &trunk.Name, &trunk.Provider, &trunk.SIPDomain, &trunk.OutboundProxy, &trunk.AuthType, &trunk.AuthUsername, &trunk.HasCredentials, &trunk.Enabled, &trunk.ProvisioningState)
	return trunk, err
}

func (r *Repository) UpdateSIPTrunk(ctx context.Context, trunk SIPTrunk, secretCiphertext []byte, replaceSecret bool) (bool, error) {
	var result sql.Result
	var err error
	if trunk.AuthType == "ip_acl" {
		result, err = r.db.ExecContext(ctx, `UPDATE sip_trunks SET name=$2,provider=$3,sip_domain=$4,outbound_proxy=$5,auth_type=$6,auth_username='',secret_ciphertext=NULL,updated_at=now() WHERE id=$1::uuid`, trunk.ID, trunk.Name, trunk.Provider, trunk.SIPDomain, trunk.OutboundProxy, trunk.AuthType)
	} else if replaceSecret {
		result, err = r.db.ExecContext(ctx, `UPDATE sip_trunks SET name=$2,provider=$3,sip_domain=$4,outbound_proxy=$5,auth_type=$6,auth_username=$7,secret_ciphertext=$8,updated_at=now() WHERE id=$1::uuid`, trunk.ID, trunk.Name, trunk.Provider, trunk.SIPDomain, trunk.OutboundProxy, trunk.AuthType, trunk.AuthUsername, nullableBytes(secretCiphertext))
	} else {
		result, err = r.db.ExecContext(ctx, `UPDATE sip_trunks SET name=$2,provider=$3,sip_domain=$4,outbound_proxy=$5,auth_type=$6,auth_username=$7,updated_at=now() WHERE id=$1::uuid AND secret_ciphertext IS NOT NULL`, trunk.ID, trunk.Name, trunk.Provider, trunk.SIPDomain, trunk.OutboundProxy, trunk.AuthType, trunk.AuthUsername)
	}
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (r *Repository) DeleteSIPTrunk(ctx context.Context, trunkID string) (bool, error) {
	result, err := r.db.ExecContext(ctx, `DELETE FROM sip_trunks WHERE id=$1::uuid`, trunkID)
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

func (r *Repository) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id::text,email,display_name,role FROM users WHERE active=TRUE ORDER BY display_name`)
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

func (r *Repository) GetUser(ctx context.Context, userID string) (User, error) {
	var u User
	err := r.db.QueryRowContext(ctx, `SELECT id::text,email,display_name,role FROM users WHERE id=$1::uuid AND active=TRUE`, userID).Scan(&u.ID, &u.Email, &u.Name, &u.Role)
	return u, err
}

// Assign grants a user access to one enabled extension. It deliberately stores
// no SIP password; endpoint provisioning and credential delivery are separate.
func (r *Repository) Assign(ctx context.Context, userID, extensionID, actorID string) (bool, error) {
	result, err := r.db.ExecContext(ctx, `INSERT INTO user_extensions(user_id,extension_id,assigned_by) SELECT u.id,e.id,$3::uuid FROM users u CROSS JOIN extensions e WHERE u.id=$1::uuid AND u.active=TRUE AND e.id=$2::uuid AND e.enabled=TRUE ON CONFLICT(user_id,extension_id) DO NOTHING`, userID, extensionID, actorID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (r *Repository) Unassign(ctx context.Context, userID, extensionID string) (bool, error) {
	result, err := r.db.ExecContext(ctx, `DELETE FROM user_extensions WHERE user_id=$1::uuid AND extension_id=$2::uuid`, userID, extensionID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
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
// creates an agent account. Role stays local and is never taken from Keycloak.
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

// BootstrapOwner creates the first owner exactly once. It is intended for the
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
	err = tx.QueryRowContext(ctx, `INSERT INTO users(email,display_name,password_hash,role) VALUES(lower($1),$2,$3,'owner') RETURNING id::text,email,display_name,role`, strings.TrimSpace(email), strings.TrimSpace(name), string(hash)).Scan(&user.ID, &user.Email, &user.Name, &user.Role)
	if err != nil {
		return User{}, err
	}
	if err := tx.Commit(); err != nil {
		return User{}, err
	}
	return user, nil
}

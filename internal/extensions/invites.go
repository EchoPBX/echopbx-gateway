package extensions

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/mail"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// InviteGrant is one tenant and role an invite gives. TenantName is filled in
// when an invite is read.
type InviteGrant struct {
	TenantID   string `json:"tenantId"`
	TenantName string `json:"tenantName,omitempty"`
	Role       string `json:"role"`
}

type Invite struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	ExpiresAt time.Time `json:"expiresAt"`
	// Role is set only by ListInvites: the role in the listed tenant.
	Role string `json:"role,omitempty"`
	// Grants and AccountExists are set only by InviteByToken and CreateInvite.
	Grants        []InviteGrant `json:"tenants,omitempty"`
	AccountExists bool          `json:"-"`
}

var (
	ErrInviteInvalid       = errors.New("invite is unknown, used or expired")
	ErrInviteEmailMismatch = errors.New("invite was sent to a different email address")
	ErrInviteAccountExists = errors.New("an account with this email already exists; sign in first")
	ErrInviteEmail         = errors.New("enter a valid email address")
	ErrInviteGrant         = errors.New("choose each tenant once, with a role that exists in it")
	ErrInviteName          = errors.New("enter a name")
	ErrInvitePassword      = errors.New("password must be between 12 and 72 bytes")
)

// CreateInvite returns the token once; only its digest is stored. The caller
// decides whether createdBy may grant these roles.
func (r *Repository) CreateInvite(ctx context.Context, email, createdBy string, grants []InviteGrant) (Invite, string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if address, err := mail.ParseAddress(email); err != nil || address.Address != email {
		return Invite{}, "", ErrInviteEmail
	}
	if len(grants) == 0 {
		return Invite{}, "", ErrInviteGrant
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return Invite{}, "", err
	}
	token := base64.RawURLEncoding.EncodeToString(buf)

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return Invite{}, "", err
	}
	defer tx.Rollback()
	invite := Invite{Email: email, Grants: grants}
	err = tx.QueryRowContext(ctx, `INSERT INTO invites(email,token_hash,created_by,expires_at) VALUES($1,$2,NULLIF($3,'')::uuid,now()+interval '7 days') RETURNING id::text,expires_at`, email, inviteHash(token), createdBy).Scan(&invite.ID, &invite.ExpiresAt)
	if err != nil {
		return Invite{}, "", err
	}
	for _, grant := range grants {
		_, err = tx.ExecContext(ctx, `INSERT INTO invite_tenants(invite_id,tenant_id,role) VALUES($1::uuid,$2::uuid,$3)`, invite.ID, grant.TenantID, grant.Role)
		if isPQ(err, "23503") || isPQ(err, "23505") || isPQ(err, "22P02") {
			return Invite{}, "", ErrInviteGrant
		}
		if err != nil {
			return Invite{}, "", err
		}
	}
	if err = tx.Commit(); err != nil {
		return Invite{}, "", err
	}
	return invite, token, nil
}

// InviteByToken returns a pending invite, or ErrInviteInvalid.
func (r *Repository) InviteByToken(ctx context.Context, token string) (Invite, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT i.id::text,i.email,i.expires_at,EXISTS(SELECT 1 FROM users u WHERE lower(u.email)=i.email),t.id::text,t.name,g.role FROM invites i JOIN invite_tenants g ON g.invite_id=i.id JOIN tenants t ON t.id=g.tenant_id WHERE i.token_hash=$1 AND i.accepted_at IS NULL AND i.expires_at>now() AND `+inviterMayGrant+` ORDER BY t.number`, inviteHash(token))
	if err != nil {
		return Invite{}, err
	}
	defer rows.Close()
	var invite Invite
	for rows.Next() {
		var grant InviteGrant
		if err := rows.Scan(&invite.ID, &invite.Email, &invite.ExpiresAt, &invite.AccountExists, &grant.TenantID, &grant.TenantName, &grant.Role); err != nil {
			return Invite{}, err
		}
		invite.Grants = append(invite.Grants, grant)
	}
	if err := rows.Err(); err != nil {
		return Invite{}, err
	}
	if len(invite.Grants) == 0 {
		return Invite{}, ErrInviteInvalid
	}
	return invite, nil
}

// ListInvites returns the pending invites into a tenant.
func (r *Repository) ListInvites(ctx context.Context, tenantID string) ([]Invite, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT i.id::text,i.email,i.expires_at,g.role FROM invites i JOIN invite_tenants g ON g.invite_id=i.id WHERE g.tenant_id=$1::uuid AND i.accepted_at IS NULL AND i.expires_at>now() AND `+inviterMayGrant+` ORDER BY i.created_at,i.id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Invite, 0)
	for rows.Next() {
		var invite Invite
		if err := rows.Scan(&invite.ID, &invite.Email, &invite.ExpiresAt, &invite.Role); err != nil {
			return nil, err
		}
		out = append(out, invite)
	}
	return out, rows.Err()
}

// DeleteInvite withdraws a tenant's part of a pending invite, and the whole
// invite once no tenant is left. It returns sql.ErrNoRows if there is none.
func (r *Repository) DeleteInvite(ctx context.Context, tenantID, id string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var locked string
	if err = tx.QueryRowContext(ctx, `SELECT id::text FROM invites WHERE id=$1::uuid AND accepted_at IS NULL FOR UPDATE`, id).Scan(&locked); err != nil {
		return noRowsForBadID(err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM invite_tenants WHERE invite_id=$1::uuid AND tenant_id=$2::uuid`, id, tenantID)
	if err != nil {
		return noRowsForBadID(err)
	}
	if err = requireRow(result); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM invites WHERE id=$1::uuid AND NOT EXISTS(SELECT 1 FROM invite_tenants WHERE invite_id=$1::uuid)`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// AcceptInvite adds an existing account to the invite's tenants. A tenant the
// account already belongs to keeps its current role.
func (r *Repository) AcceptInvite(ctx context.Context, token, userID string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	inviteID, invited, err := lockInvite(ctx, tx, token)
	if err != nil {
		return err
	}
	var email string
	err = tx.QueryRowContext(ctx, `SELECT email FROM users WHERE id=$1::uuid AND active=TRUE`, userID).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !strings.EqualFold(email, invited)) {
		return ErrInviteEmailMismatch
	}
	if err != nil {
		return err
	}
	if err = consumeInvite(ctx, tx, inviteID, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// AcceptInviteNewUser creates the invited account with a local password and
// adds it to the invite's tenants.
func (r *Repository) AcceptInviteNewUser(ctx context.Context, token, name, password string) (User, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, err
	}
	defer tx.Rollback()
	inviteID, email, err := lockInvite(ctx, tx, token)
	if err != nil {
		return User{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return User{}, ErrInviteName
	}
	if len(password) < 12 || len(password) > 72 {
		return User{}, ErrInvitePassword
	}
	var exists bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE lower(email)=$1)`, email).Scan(&exists); err != nil {
		return User{}, err
	}
	if exists {
		return User{}, ErrInviteAccountExists
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return User{}, err
	}
	var user User
	err = tx.QueryRowContext(ctx, `INSERT INTO users(email,display_name,password_hash) VALUES($1,$2,$3) RETURNING id::text,email,display_name,role`, email, name, string(hash)).Scan(&user.ID, &user.Email, &user.Name, &user.Role)
	if isPQ(err, "23505") {
		return User{}, ErrInviteAccountExists
	}
	if err != nil {
		return User{}, err
	}
	if err = consumeInvite(ctx, tx, inviteID, user.ID); err != nil {
		return User{}, err
	}
	if err = tx.Commit(); err != nil {
		return User{}, err
	}
	return user, nil
}

// lockInvite holds a pending invite until the transaction ends, so that it can
// be used only once.
func lockInvite(ctx context.Context, tx *sql.Tx, token string) (id, email string, err error) {
	err = tx.QueryRowContext(ctx, `SELECT id::text,email FROM invites WHERE token_hash=$1 AND accepted_at IS NULL AND expires_at>now() FOR UPDATE`, inviteHash(token)).Scan(&id, &email)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrInviteInvalid
	}
	return id, email, err
}

func consumeInvite(ctx context.Context, tx *sql.Tx, inviteID, userID string) error {
	// Member changes in these tenants wait, so the sender's rights hold until commit.
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM tenants WHERE id IN (SELECT tenant_id FROM invite_tenants WHERE invite_id=$1::uuid) ORDER BY id FOR NO KEY UPDATE`, inviteID); err != nil {
		return err
	}
	const valid = `FROM invite_tenants g JOIN invites i ON i.id=g.invite_id WHERE i.id=$1::uuid AND ` + inviterMayGrant
	var granted bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 `+valid+`)`, inviteID).Scan(&granted); err != nil {
		return err
	}
	if !granted {
		return ErrInviteInvalid
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO tenant_memberships(tenant_id,user_id,role) SELECT g.tenant_id,$2::uuid,g.role `+valid+` ON CONFLICT(tenant_id,user_id) DO NOTHING`, inviteID, userID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE invites SET accepted_at=now() WHERE id=$1::uuid`, inviteID)
	return err
}

func inviteHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

package extensions

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/lib/pq"
)

var dialNumberPattern = regexp.MustCompile(`^\+?[0-9*#]{2,32}$`)

var ErrContactExists = errors.New("contact already exists")

type Contact struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Number string `json:"number"`
}

type CallRecord struct {
	ID              string    `json:"id"`
	Direction       string    `json:"direction"`
	RemoteNumber    string    `json:"remoteNumber"`
	ExtensionNumber string    `json:"extensionNumber,omitempty"`
	StartedAt       time.Time `json:"startedAt"`
	EndedAt         time.Time `json:"endedAt"`
	Disposition     string    `json:"disposition"`
}

// NormalizeDialNumber accepts the same characters the web phone dials.
func NormalizeDialNumber(raw string) (string, error) {
	cleaned := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '(', ')', '-':
			return -1
		default:
			return r
		}
	}, strings.TrimSpace(raw))
	if !dialNumberPattern.MatchString(cleaned) {
		return "", errors.New("enter a valid phone number or extension")
	}
	return cleaned, nil
}

func ValidCallDirection(value string) bool {
	return value == "incoming" || value == "outgoing"
}

func ValidCallDisposition(value string) bool {
	switch value {
	case "answered", "missed", "cancelled", "failed":
		return true
	default:
		return false
	}
}

func (r *Repository) ListContacts(ctx context.Context, tenantID, userID string) ([]Contact, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id::text, display_name, number FROM contacts WHERE tenant_id=$1::uuid AND user_id=$2::uuid ORDER BY lower(display_name), number`, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Contact, 0)
	for rows.Next() {
		var contact Contact
		if err := rows.Scan(&contact.ID, &contact.Name, &contact.Number); err != nil {
			return nil, err
		}
		out = append(out, contact)
	}
	return out, rows.Err()
}

func (r *Repository) SaveContact(ctx context.Context, tenantID, userID, name, number string) (Contact, error) {
	var contact Contact
	err := r.db.QueryRowContext(ctx, `
		INSERT INTO contacts (tenant_id, user_id, display_name, number)
		VALUES ($1::uuid, $2::uuid, $3, $4)
		ON CONFLICT (tenant_id, user_id, number) DO UPDATE
		SET display_name=EXCLUDED.display_name, updated_at=now()
		RETURNING id::text, display_name, number`, tenantID, userID, name, number).Scan(&contact.ID, &contact.Name, &contact.Number)
	return contact, err
}

func (r *Repository) UpdateContact(ctx context.Context, tenantID, userID, contactID, name, number string) (Contact, error) {
	var contact Contact
	err := r.db.QueryRowContext(ctx, `
		UPDATE contacts SET display_name=$3, number=$4, updated_at=now()
		WHERE id=$1::uuid AND user_id=$2::uuid AND tenant_id=$5::uuid
		RETURNING id::text, display_name, number`, contactID, userID, name, number, tenantID).Scan(&contact.ID, &contact.Name, &contact.Number)
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" {
		return Contact{}, ErrContactExists
	}
	return contact, err
}

func (r *Repository) DeleteContact(ctx context.Context, tenantID, userID, contactID string) (bool, error) {
	result, err := r.db.ExecContext(ctx, `DELETE FROM contacts WHERE id=$1::uuid AND user_id=$2::uuid AND tenant_id=$3::uuid`, contactID, userID, tenantID)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

func (r *Repository) ListCalls(ctx context.Context, tenantID, userID string, limit, offset int, from, to *time.Time) ([]CallRecord, int, error) {
	var fromArg, toArg any
	if from != nil {
		fromArg = *from
	}
	if to != nil {
		toArg = *to
	}
	var total int
	if err := r.db.QueryRowContext(ctx, `
		SELECT count(*) FROM call_records
		WHERE tenant_id=$1::uuid AND user_id=$2::uuid
		  AND ($3::timestamptz IS NULL OR started_at >= $3)
		  AND ($4::timestamptz IS NULL OR started_at < $4)`, tenantID, userID, fromArg, toArg).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT c.id::text, c.direction, c.remote_number, COALESCE(e.extension, ''), c.started_at, c.ended_at, c.disposition
		FROM call_records c
		LEFT JOIN extensions e ON e.tenant_id = c.tenant_id AND e.id = c.extension_id
		WHERE c.tenant_id=$1::uuid AND c.user_id=$2::uuid
		  AND ($3::timestamptz IS NULL OR c.started_at >= $3)
		  AND ($4::timestamptz IS NULL OR c.started_at < $4)
		ORDER BY c.started_at DESC
		LIMIT $5 OFFSET $6`, tenantID, userID, fromArg, toArg, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]CallRecord, 0)
	for rows.Next() {
		var record CallRecord
		if err := rows.Scan(&record.ID, &record.Direction, &record.RemoteNumber, &record.ExtensionNumber, &record.StartedAt, &record.EndedAt, &record.Disposition); err != nil {
			return nil, 0, err
		}
		out = append(out, record)
	}
	return out, total, rows.Err()
}

func (r *Repository) RecordCall(ctx context.Context, tenantID, userID, extensionID, direction, number, disposition string, startedAt, endedAt time.Time) (CallRecord, error) {
	var record CallRecord
	err := r.db.QueryRowContext(ctx, `
		INSERT INTO call_records (tenant_id, user_id, extension_id, direction, remote_number, started_at, ended_at, disposition)
		SELECT ue.tenant_id, u.id, e.id, $3, $4, $5, $6, $7
		FROM users u
		JOIN user_extensions ue ON ue.user_id=u.id
		JOIN extensions e ON e.tenant_id=ue.tenant_id AND e.id=ue.extension_id
		WHERE u.id=$1::uuid AND u.active=TRUE AND e.id=$2::uuid AND e.enabled=TRUE AND ue.tenant_id=$8::uuid
		RETURNING id::text, direction, remote_number, started_at, ended_at, disposition`,
		userID, extensionID, direction, number, startedAt, endedAt, disposition, tenantID,
	).Scan(&record.ID, &record.Direction, &record.RemoteNumber, &record.StartedAt, &record.EndedAt, &record.Disposition)
	if errors.Is(err, sql.ErrNoRows) {
		return CallRecord{}, sql.ErrNoRows
	}
	return record, err
}

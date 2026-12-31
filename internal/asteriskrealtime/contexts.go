package asteriskrealtime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
)

// contextsFile is the Asterisk configuration file whose ast_config rows EchoPBX
// owns. Asterisk includes it from extensions.conf.
const contextsFile = "echopbx_dialplan.conf"

// SyncContexts replaces the contexts EchoPBX declares to Asterisk. Each one only
// switches to the Realtime extensions table; Asterisk sees the change after
// pbx_config.so is reloaded. No other file's rows are touched.
func (p *Projector) SyncContexts(ctx context.Context, names []string) error {
	if !p.Ready() {
		return sql.ErrConnDone
	}
	names = slices.Clone(names)
	slices.Sort(names)
	names = slices.Compact(names)
	for _, name := range names {
		if !dialplan.ValidContext(name) {
			return fmt.Errorf("refusing to declare the invalid context %q", name)
		}
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Without this two replacements can both delete, then both insert.
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "echopbx-ast-config"); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM ast_config WHERE filename=$1`, contextsFile); err != nil {
		return err
	}
	for i, name := range names {
		if _, err = tx.ExecContext(ctx, `INSERT INTO ast_config (cat_metric, var_metric, commented, filename, category, var_name, var_val) VALUES ($1, 0, 0, $2, $3, 'switch', $4)`, i+1, contextsFile, name, "Realtime/"+name+"@extensions"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteTenantDialplan removes every Realtime route in a tenant's contexts.
// Tenant 1 has no prefix of its own, so it is refused.
func (p *Projector) DeleteTenantDialplan(ctx context.Context, tenantNumber int) error {
	if !p.Ready() {
		return sql.ErrConnDone
	}
	if tenantNumber < 2 || tenantNumber > 999 {
		return errors.New("refusing to remove the dialplan of this tenant number")
	}
	_, err := p.db.ExecContext(ctx, `DELETE FROM extensions WHERE context LIKE $1`, fmt.Sprintf("echopbx-t%03d-%%", tenantNumber))
	return err
}

// validateContextsSchema checks what SyncContexts needs.
func (p *Projector) validateContextsSchema(ctx context.Context) error {
	var rows int
	var writable, sequenceUsable bool
	err := p.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM (SELECT id, cat_metric, var_metric, commented, filename, category, var_name, var_val FROM ast_config LIMIT 0) AS config_schema),
		has_table_privilege(current_user, 'ast_config', 'SELECT') AND has_table_privilege(current_user, 'ast_config', 'INSERT') AND has_table_privilege(current_user, 'ast_config', 'DELETE'),
		has_sequence_privilege(current_user, 'ast_config_id_seq', 'USAGE')`).Scan(&rows, &writable, &sequenceUsable)
	if err != nil {
		return fmt.Errorf("validate Asterisk Realtime ast_config schema: %w", err)
	}
	if !writable {
		return errors.New("configured Asterisk Realtime role needs SELECT, INSERT, and DELETE on ast_config")
	}
	if !sequenceUsable {
		return errors.New("Asterisk Realtime role needs USAGE on sequence ast_config_id_seq")
	}
	return nil
}

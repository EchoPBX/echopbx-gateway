package asteriskrealtime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
)

// ReplaceLinks makes the call-between-tenants rows of one phone context exactly
// routes, keyed by the literal extension such as *12*101. Every route must pass
// dialplan.VerifyLink for this context, or nothing is written. Extensions that
// are absent from routes lose their generated rows; a nil map removes them all.
// A link extension that holds rows EchoPBX did not write is an error, and every
// other row in the context is left as it is.
func (p *Projector) ReplaceLinks(ctx context.Context, contextName string, routes map[string][]dialplan.Application) error {
	if !p.Ready() {
		return sql.ErrConnDone
	}
	if len(routes) > 0 && !dialplan.ValidContext(contextName) {
		return fmt.Errorf("refusing to write links into the invalid context %q", contextName)
	}
	for extension, apps := range routes {
		if !dialplan.IsLinkExtension(extension) {
			return fmt.Errorf("refusing to write %q as a link", extension)
		}
		if err := dialplan.VerifyLink(contextName, extension, apps); err != nil {
			return err
		}
	}
	wanted := slices.Sorted(maps.Keys(routes))

	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Without this two writes to one context can interleave their deletes and inserts.
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "echopbx-links:"+contextName); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT exten, priority, app, appdata FROM extensions WHERE context=$1 AND exten LIKE '*%' ORDER BY exten, priority FOR UPDATE`, contextName)
	if err != nil {
		return err
	}
	existing := map[string][]dialplan.Application{}
	for rows.Next() {
		var extension string
		var app dialplan.Application
		if err := rows.Scan(&extension, &app.Priority, &app.App, &app.AppData); err != nil {
			_ = rows.Close()
			return err
		}
		existing[extension] = append(existing[extension], app)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	var stale []string
	for extension, apps := range existing {
		if !dialplan.IsLinkExtension(extension) {
			continue
		}
		_, keep := routes[extension]
		if !isGeneratedLink(apps) {
			if keep {
				return errors.New("link extension is already owned by another configuration")
			}
			continue
		}
		if !keep {
			stale = append(stale, extension)
		}
	}
	for _, extension := range stale {
		if _, err = tx.ExecContext(ctx, `DELETE FROM extensions WHERE context=$1 AND exten=$2`, contextName, extension); err != nil {
			return err
		}
	}
	for _, extension := range wanted {
		if _, err = tx.ExecContext(ctx, `DELETE FROM extensions WHERE context=$1 AND exten=$2`, contextName, extension); err != nil {
			return err
		}
		for _, app := range routes[extension] {
			if _, err = tx.ExecContext(ctx, `INSERT INTO extensions (context, exten, priority, app, appdata) VALUES ($1,$2,$3,$4,$5)`, contextName, extension, app.Priority, app.App, app.AppData); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// isGeneratedLink recognises the rows LinkApps writes: the first row stores the
// caller's endpoint in ECHOPBX_E.
func isGeneratedLink(apps []dialplan.Application) bool {
	return len(apps) > 0 && apps[0].Priority == 1 && apps[0].App == "Set" && strings.HasPrefix(apps[0].AppData, "ECHOPBX_E=")
}

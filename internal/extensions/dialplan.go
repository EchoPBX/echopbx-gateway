package extensions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
)

var ErrDialplanContextExists = errors.New("dialplan context already exists")
var ErrDialplanContextInUse = errors.New("dialplan context still has routes")
var ErrDialplanContextName = errors.New("context names starting echopbx-t<tenant number>- belong to that tenant")

var tenantContextPattern = regexp.MustCompile(`^echopbx-t[0-9]{3}-`)

// DialplanContextNameAllowed reports whether a tenant may create this context.
// Asterisk has one namespace: every tenant but the first is confined to
// echopbx-t<NNN>-, and tenant 1 stays out of those.
func DialplanContextNameAllowed(tenantNumber int, name string) bool {
	// Flow contexts are generated, like inbound ones.
	if dialplan.IsFlowContext(name) {
		return false
	}
	// Inbound contexts hold the copies of destination routes that EchoPBX writes
	// for lines; no tenant owns one by name.
	if dialplan.IsInboundContext(name) {
		return false
	}
	if tenantNumber == 1 {
		return !tenantContextPattern.MatchString(name)
	}
	return strings.HasPrefix(name, fmt.Sprintf("echopbx-t%03d-", tenantNumber))
}

// ensureContext creates the context for the tenant unless it has it already. It
// returns sql.ErrNoRows when another tenant has it.
func ensureContext(ctx context.Context, tx *sql.Tx, tenantID, name string) error {
	var owned bool
	err := tx.QueryRowContext(ctx, `SELECT tenant_id=$1::uuid FROM dialplan_contexts WHERE name=$2`, tenantID, name).Scan(&owned)
	if errors.Is(err, sql.ErrNoRows) {
		var number int
		if err = tx.QueryRowContext(ctx, `SELECT number FROM tenants WHERE id=$1::uuid`, tenantID).Scan(&number); err != nil {
			return err
		}
		if !DialplanContextNameAllowed(number, name) {
			return ErrDialplanContextName
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO dialplan_contexts(tenant_id,name) VALUES($1::uuid,$2) ON CONFLICT(name) DO NOTHING`, tenantID, name); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT tenant_id=$1::uuid FROM dialplan_contexts WHERE name=$2`, tenantID, name).Scan(&owned)
	}
	if err == nil && !owned {
		return sql.ErrNoRows
	}
	return err
}

func (r *Repository) EnsureDialplanContext(ctx context.Context, tenantID, name string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = ensureContext(ctx, tx, tenantID, name); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *Repository) CreateDialplanContext(ctx context.Context, tenantID, name string) error {
	var number int
	if err := r.db.QueryRowContext(ctx, `SELECT number FROM tenants WHERE id=$1::uuid`, tenantID).Scan(&number); err != nil {
		return err
	}
	if !DialplanContextNameAllowed(number, name) {
		return ErrDialplanContextName
	}
	_, err := r.db.ExecContext(ctx, `INSERT INTO dialplan_contexts(tenant_id,name) VALUES($1::uuid,$2)`, tenantID, name)
	if isPQ(err, "23505") {
		return ErrDialplanContextExists
	}
	return err
}

func (r *Repository) DeleteDialplanContext(ctx context.Context, tenantID, name string) error {
	result, err := r.db.ExecContext(ctx, `DELETE FROM dialplan_contexts c WHERE c.tenant_id=$1::uuid AND c.name=$2 AND NOT EXISTS (SELECT 1 FROM dialplan_routes r WHERE r.context=c.name)`, tenantID, name)
	if err != nil {
		return err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if deleted == 1 {
		return nil
	}
	exists, err := r.DialplanContextExists(ctx, tenantID, name)
	if err != nil {
		return err
	}
	if !exists {
		return sql.ErrNoRows
	}
	return ErrDialplanContextInUse
}

// AsteriskContextNames lists every tenant's dialplan contexts, plus the phone
// context of each tenant after the first whether or not it has routes yet, and
// the inbound context of every tenant that has a PSTN gateway line.
func (r *Repository) AsteriskContextNames(ctx context.Context) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT name FROM dialplan_contexts UNION SELECT 'echopbx-t' || lpad(number::text,3,'0') || '-internal' FROM tenants WHERE number>1 UNION SELECT 'echopbx-t' || lpad(t.number::text,3,'0') || '-inbound' FROM tenants t WHERE EXISTS (SELECT 1 FROM sip_trunks s WHERE s.tenant_id=t.id AND s.provider='pstn') UNION SELECT 'echopbx-t' || lpad(t.number::text,3,'0') || '-flows' FROM tenants t WHERE EXISTS (SELECT 1 FROM call_flows f WHERE f.tenant_id=t.id) OR EXISTS (SELECT 1 FROM queues q WHERE q.tenant_id=t.id) ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// DialplanContextExists reports whether the tenant has the context.
func (r *Repository) DialplanContextExists(ctx context.Context, tenantID, name string) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM dialplan_contexts WHERE tenant_id=$1::uuid AND name=$2)`, tenantID, name).Scan(&exists)
	return exists, err
}

// DialplanContextTaken reports whether another tenant has the context.
func (r *Repository) DialplanContextTaken(ctx context.Context, tenantID, name string) (bool, error) {
	var taken bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM dialplan_contexts WHERE tenant_id<>$1::uuid AND name=$2)`, tenantID, name).Scan(&taken)
	return taken, err
}

func (r *Repository) DialplanEndpointExists(ctx context.Context, tenantID, endpointID string) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM extensions WHERE tenant_id=$1::uuid AND sip_endpoint_id=$2 AND enabled=TRUE)`, tenantID, endpointID).Scan(&exists)
	return exists, err
}

func (r *Repository) DialplanRouteLength(ctx context.Context, tenantID, contextName, extension string) (int, bool, error) {
	var count int
	err := r.db.QueryRowContext(ctx, `SELECT count(s.id) FROM dialplan_routes r JOIN dialplan_contexts c ON c.name=r.context LEFT JOIN dialplan_steps s ON s.route_id=r.id WHERE c.tenant_id=$1::uuid AND r.context=$2 AND r.extension=$3 GROUP BY r.id`, tenantID, contextName, extension).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return count, err == nil, err
}

func (r *Repository) ListDialplan(ctx context.Context, tenantID string) ([]string, []dialplan.Route, error) {
	contextRows, err := r.db.QueryContext(ctx, `SELECT name FROM dialplan_contexts WHERE tenant_id=$1::uuid ORDER BY name`, tenantID)
	if err != nil {
		return nil, nil, err
	}
	defer contextRows.Close()
	names := make([]string, 0)
	for contextRows.Next() {
		var name string
		if err := contextRows.Scan(&name); err != nil {
			return nil, nil, err
		}
		names = append(names, name)
	}
	if err := contextRows.Err(); err != nil {
		return nil, nil, err
	}
	routes, err := r.queryRoutes(ctx, `SELECT r.id::text,r.context,r.extension,r.display_name,s.position,s.kind,s.config FROM dialplan_routes r JOIN dialplan_contexts c ON c.name=r.context LEFT JOIN dialplan_steps s ON s.route_id=r.id WHERE c.tenant_id=$1::uuid ORDER BY r.context,r.extension,s.position`, []any{tenantID})
	return names, routes, err
}

func (r *Repository) GetDialplanRoute(ctx context.Context, tenantID, contextName, extension string) (dialplan.Route, error) {
	routes, err := r.queryRoutes(ctx, `SELECT r.id::text,r.context,r.extension,r.display_name,s.position,s.kind,s.config FROM dialplan_routes r JOIN dialplan_contexts c ON c.name=r.context LEFT JOIN dialplan_steps s ON s.route_id=r.id WHERE c.tenant_id=$1::uuid AND r.context=$2 AND r.extension=$3 ORDER BY s.position`, []any{tenantID, contextName, extension})
	if err != nil {
		return dialplan.Route{}, err
	}
	if len(routes) == 0 {
		return dialplan.Route{}, sql.ErrNoRows
	}
	return routes[0], nil
}

func (r *Repository) SaveDialplanRoute(ctx context.Context, tenantID string, route dialplan.Route) (dialplan.Route, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return dialplan.Route{}, err
	}
	defer tx.Rollback()
	if err = ensureContext(ctx, tx, tenantID, route.Context); err != nil {
		return dialplan.Route{}, err
	}
	var id string
	if err = tx.QueryRowContext(ctx, `INSERT INTO dialplan_routes(context,extension,display_name) VALUES($1,$2,$3) ON CONFLICT(context,extension) DO UPDATE SET display_name=EXCLUDED.display_name,updated_at=now() RETURNING id::text`, route.Context, route.Extension, route.Name).Scan(&id); err != nil {
		return dialplan.Route{}, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM dialplan_steps WHERE route_id=$1::uuid`, id); err != nil {
		return dialplan.Route{}, err
	}
	for position, step := range route.Steps {
		stored := step
		stored.Kind, stored.App, stored.AppData = "", "", ""
		config, err := json.Marshal(stored)
		if err != nil {
			return dialplan.Route{}, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO dialplan_steps(route_id,position,kind,config) VALUES($1::uuid,$2,$3,$4::jsonb)`, id, position+1, step.Kind, config); err != nil {
			return dialplan.Route{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return dialplan.Route{}, err
	}
	route.ID = id
	route.Managed = true
	route.ReadOnly = false
	route.Reason = ""
	return route, nil
}

func (r *Repository) SaveDefaultDialplan(ctx context.Context, tenantID, contextName, extension, endpointID string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = ensureContext(ctx, tx, tenantID, contextName); err != nil {
		return err
	}
	var id string
	err = tx.QueryRowContext(ctx, `INSERT INTO dialplan_routes(context,extension,display_name) VALUES($1,$2,$3) ON CONFLICT(context,extension) DO NOTHING RETURNING id::text`, contextName, extension, "Extension "+extension).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	config, err := json.Marshal(dialplan.Step{EndpointID: endpointID, Timeout: 30})
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO dialplan_steps(route_id,position,kind,config) VALUES($1::uuid,1,'dial',$2::jsonb)`, id, config); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *Repository) DeleteDialplanRoute(ctx context.Context, tenantID, contextName, extension string) (bool, error) {
	result, err := r.db.ExecContext(ctx, `DELETE FROM dialplan_routes r USING dialplan_contexts c WHERE c.name=r.context AND c.tenant_id=$1::uuid AND r.context=$2 AND r.extension=$3`, tenantID, contextName, extension)
	if err != nil {
		return false, err
	}
	deleted, err := result.RowsAffected()
	return deleted > 0, err
}

func (r *Repository) ExtensionIdentity(ctx context.Context, tenantID, extensionID string) (string, string, error) {
	var number, endpointID string
	err := r.db.QueryRowContext(ctx, `SELECT extension,sip_endpoint_id FROM extensions WHERE tenant_id=$1::uuid AND id=$2::uuid AND enabled=TRUE`, tenantID, extensionID).Scan(&number, &endpointID)
	return number, endpointID, err
}

func (r *Repository) queryRoutes(ctx context.Context, query string, args []any) ([]dialplan.Route, error) {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	routes := make([]dialplan.Route, 0)
	index := map[string]int{}
	for rows.Next() {
		var id, contextName, extension, name string
		var position sql.NullInt64
		var kind sql.NullString
		var config []byte
		if err := rows.Scan(&id, &contextName, &extension, &name, &position, &kind, &config); err != nil {
			return nil, err
		}
		at, ok := index[id]
		if !ok {
			at = len(routes)
			index[id] = at
			routes = append(routes, dialplan.Route{ID: id, Context: contextName, Extension: extension, Name: name, Managed: true, Steps: []dialplan.Step{}})
		}
		if !kind.Valid {
			continue
		}
		var step dialplan.Step
		if len(config) > 0 {
			if err := json.Unmarshal(config, &step); err != nil {
				return nil, err
			}
		}
		step.Kind = kind.String
		routes[at].Steps = append(routes[at].Steps, step)
	}
	return routes, rows.Err()
}

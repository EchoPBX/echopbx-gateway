package extensions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/lib/pq"
)

var ErrDialplanContextExists = errors.New("dialplan context already exists")
var ErrDialplanContextInUse = errors.New("dialplan context still has routes")

func (r *Repository) EnsureDialplanContext(ctx context.Context, name string) error {
	_, err := r.db.ExecContext(ctx, `INSERT INTO dialplan_contexts(name) VALUES($1) ON CONFLICT(name) DO NOTHING`, name)
	return err
}

func (r *Repository) CreateDialplanContext(ctx context.Context, name string) error {
	_, err := r.db.ExecContext(ctx, `INSERT INTO dialplan_contexts(name) VALUES($1)`, name)
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" {
		return ErrDialplanContextExists
	}
	return err
}

func (r *Repository) DeleteDialplanContext(ctx context.Context, name string) error {
	result, err := r.db.ExecContext(ctx, `DELETE FROM dialplan_contexts c WHERE c.name=$1 AND NOT EXISTS (SELECT 1 FROM dialplan_routes r WHERE r.context=c.name)`, name)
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
	var exists bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM dialplan_contexts WHERE name=$1)`, name).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return sql.ErrNoRows
	}
	return ErrDialplanContextInUse
}

func (r *Repository) DialplanContextExists(ctx context.Context, name string) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM dialplan_contexts WHERE name=$1)`, name).Scan(&exists)
	return exists, err
}

func (r *Repository) DialplanEndpointExists(ctx context.Context, endpointID string) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM extensions WHERE sip_endpoint_id=$1 AND enabled=TRUE)`, endpointID).Scan(&exists)
	return exists, err
}

func (r *Repository) DialplanRouteLength(ctx context.Context, contextName, extension string) (int, bool, error) {
	var count int
	err := r.db.QueryRowContext(ctx, `SELECT count(s.id) FROM dialplan_routes r LEFT JOIN dialplan_steps s ON s.route_id=r.id WHERE r.context=$1 AND r.extension=$2 GROUP BY r.id`, contextName, extension).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return count, err == nil, err
}

func (r *Repository) ListDialplan(ctx context.Context) ([]string, []dialplan.Route, error) {
	contextRows, err := r.db.QueryContext(ctx, `SELECT name FROM dialplan_contexts ORDER BY name`)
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
	routes, err := r.queryRoutes(ctx, `SELECT r.id::text,r.context,r.extension,r.display_name,s.position,s.kind,s.config FROM dialplan_routes r LEFT JOIN dialplan_steps s ON s.route_id=r.id ORDER BY r.context,r.extension,s.position`, nil)
	return names, routes, err
}

func (r *Repository) GetDialplanRoute(ctx context.Context, contextName, extension string) (dialplan.Route, error) {
	routes, err := r.queryRoutes(ctx, `SELECT r.id::text,r.context,r.extension,r.display_name,s.position,s.kind,s.config FROM dialplan_routes r LEFT JOIN dialplan_steps s ON s.route_id=r.id WHERE r.context=$1 AND r.extension=$2 ORDER BY s.position`, []any{contextName, extension})
	if err != nil {
		return dialplan.Route{}, err
	}
	if len(routes) == 0 {
		return dialplan.Route{}, sql.ErrNoRows
	}
	return routes[0], nil
}

func (r *Repository) SaveDialplanRoute(ctx context.Context, route dialplan.Route) (dialplan.Route, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return dialplan.Route{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO dialplan_contexts(name) VALUES($1) ON CONFLICT(name) DO NOTHING`, route.Context); err != nil {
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

func (r *Repository) SaveDefaultDialplan(ctx context.Context, contextName, extension, endpointID string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO dialplan_contexts(name) VALUES($1) ON CONFLICT(name) DO NOTHING`, contextName); err != nil {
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

func (r *Repository) DeleteDialplanRoute(ctx context.Context, contextName, extension string) (bool, error) {
	result, err := r.db.ExecContext(ctx, `DELETE FROM dialplan_routes WHERE context=$1 AND extension=$2`, contextName, extension)
	if err != nil {
		return false, err
	}
	deleted, err := result.RowsAffected()
	return deleted > 0, err
}

func (r *Repository) ExtensionIdentity(ctx context.Context, extensionID string) (string, string, error) {
	var number, endpointID string
	err := r.db.QueryRowContext(ctx, `SELECT extension,sip_endpoint_id FROM extensions WHERE id=$1::uuid AND enabled=TRUE`, extensionID).Scan(&number, &endpointID)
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

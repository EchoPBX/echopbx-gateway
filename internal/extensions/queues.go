package extensions

import (
	"context"
	"database/sql"

	"github.com/EchoPBX/echopbx-gateway/internal/queue"
	"github.com/lib/pq"
)

// queueColumns is for queries that alias queues as q and tenants as t.
const queueColumns = `q.id::text,t.id::text,t.number,q.key,q.name,q.number,q.strategy,q.ring_seconds,q.retry_seconds,q.wrapup_seconds,q.max_callers,q.autopause_after,q.music`

const queueFrom = ` FROM queues q JOIN tenants t ON t.id=q.tenant_id`

// queueDefaults fills an empty strategy and music name. Numbers are stored as
// given: zero is a real value for retry, wrapup, max callers and autopause.
func queueDefaults(c queue.Config) queue.Config {
	if c.Strategy == "" {
		c.Strategy = queue.StrategyRingAll
	}
	if c.Music == "" {
		c.Music = "default"
	}
	return c
}

func scanQueue(row interface{ Scan(...any) error }) (queue.Config, error) {
	var c queue.Config
	var strategy string
	err := row.Scan(&c.ID, &c.TenantID, &c.TenantNumber, &c.Key, &c.Name, &c.Number, &strategy, &c.RingSeconds, &c.RetrySeconds, &c.WrapupSeconds, &c.MaxCallers, &c.AutopauseAfter, &c.Music)
	c.Strategy = queue.Strategy(strategy)
	return c, err
}

func (r *Repository) ListQueues(ctx context.Context, tenantID string) ([]queue.Config, error) {
	return r.queryQueues(ctx, `SELECT `+queueColumns+queueFrom+` WHERE q.tenant_id=$1::uuid ORDER BY q.number,q.id`, tenantID)
}

// AllQueues lists the queues of every tenant, for the runtime at startup.
func (r *Repository) AllQueues(ctx context.Context) ([]queue.Config, error) {
	return r.queryQueues(ctx, `SELECT `+queueColumns+queueFrom+` ORDER BY t.number,q.number,q.id`)
}

func (r *Repository) queryQueues(ctx context.Context, query string, args ...any) ([]queue.Config, error) {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]queue.Config, 0)
	for rows.Next() {
		c, err := scanQueue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SaveQueue creates the queue when it has no ID and replaces it otherwise. The
// settings are checked against their ranges first; see queue.Config.Validate.
func (r *Repository) SaveQueue(ctx context.Context, tenantID string, c queue.Config) (queue.Config, error) {
	c = queueDefaults(c)
	if err := c.Validate(); err != nil {
		return queue.Config{}, err
	}
	if c.ID == "" {
		return scanQueue(r.db.QueryRowContext(ctx,
			`WITH q AS (INSERT INTO queues(tenant_id,name,number,strategy,ring_seconds,retry_seconds,wrapup_seconds,max_callers,autopause_after,music)
			             VALUES($1::uuid,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING *)
			 SELECT `+queueColumns+` FROM q JOIN tenants t ON t.id=q.tenant_id`,
			tenantID, c.Name, c.Number, string(c.Strategy), c.RingSeconds, c.RetrySeconds, c.WrapupSeconds, c.MaxCallers, c.AutopauseAfter, c.Music))
	}
	saved, err := scanQueue(r.db.QueryRowContext(ctx,
		`WITH q AS (UPDATE queues SET name=$3,number=$4,strategy=$5,ring_seconds=$6,retry_seconds=$7,wrapup_seconds=$8,max_callers=$9,autopause_after=$10,music=$11,updated_at=now()
		             WHERE tenant_id=$1::uuid AND id=$2::uuid RETURNING *)
		 SELECT `+queueColumns+` FROM q JOIN tenants t ON t.id=q.tenant_id`,
		tenantID, c.ID, c.Name, c.Number, string(c.Strategy), c.RingSeconds, c.RetrySeconds, c.WrapupSeconds, c.MaxCallers, c.AutopauseAfter, c.Music))
	return saved, noRowsForBadID(err)
}

// DeleteQueue removes a queue with its members and turns.
func (r *Repository) DeleteQueue(ctx context.Context, tenantID, id string) error {
	result, err := r.db.ExecContext(ctx, `DELETE FROM queues WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, id)
	if err != nil {
		return noRowsForBadID(err)
	}
	return requireRow(result)
}

// QueueMembers lists the extensions allowed in a queue. Endpoints are empty
// when the extension is disabled. It takes no tenant ID: the caller must check
// that the queue belongs to its tenant first.
func (r *Repository) QueueMembers(ctx context.Context, queueID string) ([]queue.Member, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT e.id::text,e.extension,e.display_name,e.enabled,e.sip_endpoint_id,e.softphone_enabled,e.sip_enabled,m.joined,m.paused,m.missed,m.last_call_at
		FROM queue_members m JOIN extensions e ON e.tenant_id=m.tenant_id AND e.id=m.extension_id
		WHERE m.queue_id=$1::uuid ORDER BY e.extension,e.id`, queueID)
	if err != nil {
		return nil, noRowsForBadID(err)
	}
	defer rows.Close()
	out := make([]queue.Member, 0)
	for rows.Next() {
		var m queue.Member
		var enabled, softphone, sip bool
		var endpoint string
		var lastCall sql.NullTime
		if err := rows.Scan(&m.ExtensionID, &m.Number, &m.Name, &enabled, &endpoint, &softphone, &sip, &m.Joined, &m.Paused, &m.Missed, &lastCall); err != nil {
			return nil, err
		}
		if enabled && softphone {
			m.Endpoints = append(m.Endpoints, endpoint)
		}
		if enabled && sip {
			m.Endpoints = append(m.Endpoints, endpoint+"_sip")
		}
		if lastCall.Valid {
			m.LastCallAt = lastCall.Time
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SetAllowed makes exactly these extensions members of the queue. Members that
// are kept keep their state; the others are removed.
func (r *Repository) SetAllowed(ctx context.Context, tenantID, queueID string, extensionIDs []string) error {
	if extensionIDs == nil {
		extensionIDs = []string{}
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return noRowsForBadID(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM queue_members WHERE tenant_id=$1::uuid AND queue_id=$2::uuid AND NOT (extension_id=ANY($3::uuid[]))`, tenantID, queueID, pq.Array(extensionIDs)); err != nil {
		return noRowsForBadID(err)
	}
	// The composite foreign keys refuse an extension or queue of another tenant.
	if _, err = tx.ExecContext(ctx, `INSERT INTO queue_members(tenant_id,queue_id,extension_id) SELECT $1::uuid,$2::uuid,unnest($3::uuid[]) ON CONFLICT DO NOTHING`, tenantID, queueID, pq.Array(extensionIDs)); err != nil {
		return noRowsForBadID(err)
	}
	return tx.Commit()
}

// SetMemberState records a member's joined, paused and missed-call state. It
// returns sql.ErrNoRows when the extension is not a member. It takes no tenant
// ID: the caller must check that the queue belongs to its tenant first.
func (r *Repository) SetMemberState(ctx context.Context, queueID, extensionID string, joined, paused bool, missed int) error {
	result, err := r.db.ExecContext(ctx, `UPDATE queue_members SET joined=$3,paused=$4,missed=$5 WHERE queue_id=$1::uuid AND extension_id=$2::uuid`, queueID, extensionID, joined, paused, missed)
	if err != nil {
		return noRowsForBadID(err)
	}
	return requireRow(result)
}

// SaveTurn inserts the turn, or updates it when its ID is already stored. An
// update applies only within the turn's own tenant and queue; a turn ID that
// belongs to another tenant or queue returns sql.ErrNoRows and changes nothing.
func (r *Repository) SaveTurn(ctx context.Context, t queue.Turn) error {
	fired := make(pq.Int64Array, len(t.Fired))
	for i, v := range t.Fired {
		fired[i] = int64(v)
	}
	result, err := r.db.ExecContext(ctx, `INSERT INTO queue_turns(id,tenant_id,queue_id,channel_id,channel_name,caller,priority,arrived_at,state,flow_id,node_id,fired,answered_by,outcome,member_channel)
		VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7,$8,$9,$10,$11,$12::integer[],$13,$14,$15)
		ON CONFLICT (id) DO UPDATE SET channel_id=EXCLUDED.channel_id,channel_name=EXCLUDED.channel_name,caller=EXCLUDED.caller,priority=EXCLUDED.priority,
			state=EXCLUDED.state,flow_id=EXCLUDED.flow_id,node_id=EXCLUDED.node_id,fired=EXCLUDED.fired,answered_by=EXCLUDED.answered_by,outcome=EXCLUDED.outcome,member_channel=EXCLUDED.member_channel
		WHERE queue_turns.tenant_id=EXCLUDED.tenant_id AND queue_turns.queue_id=EXCLUDED.queue_id`,
		t.ID, t.TenantID, t.QueueID, t.ChannelID, t.ChannelName, t.Caller, t.Priority, t.ArrivedAt, string(t.State), t.FlowID, t.NodeID, fired, t.AnsweredBy, string(t.Outcome), t.MemberChannel)
	if err != nil {
		return noRowsForBadID(err)
	}
	return requireRow(result)
}

// OpenTurns lists every turn that has not ended, across tenants, oldest first.
func (r *Repository) OpenTurns(ctx context.Context) ([]queue.Turn, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id::text,tenant_id::text,queue_id::text,channel_id,channel_name,caller,priority,arrived_at,state,flow_id,node_id,fired,answered_by,outcome,member_channel
		FROM queue_turns WHERE state<>'ended' ORDER BY arrived_at,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]queue.Turn, 0)
	for rows.Next() {
		var t queue.Turn
		var state, outcome string
		var fired pq.Int64Array
		if err := rows.Scan(&t.ID, &t.TenantID, &t.QueueID, &t.ChannelID, &t.ChannelName, &t.Caller, &t.Priority, &t.ArrivedAt, &state, &t.FlowID, &t.NodeID, &fired, &t.AnsweredBy, &outcome, &t.MemberChannel); err != nil {
			return nil, err
		}
		t.State, t.Outcome = queue.TurnState(state), queue.Outcome(outcome)
		for _, v := range fired {
			t.Fired = append(t.Fired, int(v))
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

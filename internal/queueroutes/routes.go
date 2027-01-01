// Package queueroutes resolves what the queue engine is told by the dialplan:
// which queue a flow block sends to, and where that block's lines lead. Both
// are read from the saved flow each time, so edits apply to waiting callers.
package queueroutes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/queue"
)

var errNoBlock = errors.New("the flow has no such queue block")

// Flows is the part of extensions.Repository that Routes reads.
type Flows interface {
	FlowByKey(ctx context.Context, tenantNumber, key int) (extensions.CallFlow, error)
	FlowAnyTenant(ctx context.Context, id string) (extensions.CallFlow, int, error)
}

// Routes implements queue.Routes. It is safe for concurrent use and takes no
// lock of the HTTP server's.
type Routes struct{ flows Flows }

var _ queue.Routes = Routes{}

func New(flows Flows) Routes { return Routes{flows} }

// Entry is the queue block behind an extension of one of the tenant's flows.
func (r Routes) Entry(ctx context.Context, tenantNumber, flowKey int, blockExten string) (queueID, flowID, nodeID string, priority int, err error) {
	flow, err := r.flows.FlowByKey(ctx, tenantNumber, flowKey)
	if err != nil {
		return "", "", "", 0, err
	}
	node, ok := dialplan.QueueNode(flow.Graph, flow.Key, blockExten)
	if !ok {
		return "", "", "", 0, errNoBlock
	}
	return strings.ToLower(node.Queue), flow.ID, node.ID, node.Priority, nil
}

// Exits is where the queue block's lines lead.
func (r Routes) Exits(ctx context.Context, flowID, nodeID string) (queue.Exits, error) {
	flow, tenantNumber, err := r.flows.FlowAnyTenant(ctx, flowID)
	if errors.Is(err, sql.ErrNoRows) {
		return queue.Exits{}, fmt.Errorf("%w: %w", queue.ErrRouteGone, err)
	}
	if err != nil {
		return queue.Exits{}, err
	}
	nobody, full, unavailable, back, after, ok := dialplan.QueueExits(tenantNumber, flow.Key, flow.Graph, nodeID)
	if !ok {
		return queue.Exits{}, queue.ErrRouteGone
	}
	exits := queue.Exits{Nobody: target(nobody), Full: target(full), Unavailable: target(unavailable), Back: target(back), After: map[int]queue.Target{}}
	for seconds, to := range after {
		exits.After[seconds] = target(to)
	}
	return exits, nil
}

// target reads "context,extension,1"; no line is the zero Target.
func target(label string) queue.Target {
	context, rest, _ := strings.Cut(label, ",")
	exten, _, _ := strings.Cut(rest, ",")
	return queue.Target{Context: context, Exten: exten}
}

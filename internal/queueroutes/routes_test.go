package queueroutes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/queue"
	"github.com/EchoPBX/echopbx-gateway/internal/testdb"
)

const queueID = "0b6f7c1e-0000-4000-8000-000000000001"

// graph has a queue block with a line on "nobody" and on the event after 30 s.
func graph() dialplan.FlowGraph {
	return dialplan.FlowGraph{
		Nodes: []dialplan.FlowNode{
			{ID: "start", Type: "start"},
			{ID: "q", Type: "queue", Queue: queueID, Priority: 7, After: []int{30, 60}},
			{ID: "bye", Type: "hangup"},
			{ID: "again", Type: "back"},
			{ID: "later", Type: "play", Sound: "demo-thanks"},
		},
		Edges: []dialplan.FlowEdge{
			{From: "start", Out: "next", To: "q"},
			{From: "q", Out: "nobody", To: "bye"},
			{From: "q", Out: "after:30", To: "later"},
			{From: "later", Out: "next", To: "again"},
		},
	}
}

func TestEntryAndExitsComeFromTheSavedFlow(t *testing.T) {
	ctx := context.Background()
	db := testdb.New(t).Migrate(t)
	repo, err := extensions.New(db.Config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	var first string
	if err := db.Migrator.QueryRow(`SELECT id::text FROM tenants WHERE number=1`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	other, err := repo.CreateTenant(ctx, "Beta")
	if err != nil {
		t.Fatal(err)
	}
	flow, err := repo.SaveFlow(ctx, other.ID, extensions.CallFlow{Name: "Sales", Number: "700", Graph: graph()})
	if err != nil {
		t.Fatal(err)
	}
	routes := New(repo)

	// The block extension the compiled flow hands to Stasis.
	compiled, err := dialplan.CompileFlow(other.Number, flow.Key, flow.Graph, nil, dialplan.Outside{},
		dialplan.QueueRefs{App: "app", Keys: map[string]int{queueID: 1}})
	if err != nil {
		t.Fatal(err)
	}
	block := ""
	for exten := range maps.Keys(compiled) {
		for _, a := range compiled[exten] {
			if a.App == "Stasis" && a.AppData == fmt.Sprintf("app,queue,%d,%s", flow.Key, exten) {
				block = exten
			}
		}
	}

	gotQueue, gotFlow, node, priority, err := routes.Entry(ctx, other.Number, flow.Key, block)
	if err != nil || gotQueue != queueID || gotFlow != flow.ID || node != "q" || priority != 7 {
		t.Fatalf("Entry = %q %q %q %d %v", gotQueue, gotFlow, node, priority, err)
	}
	// Another tenant's flow is not found, nor is a block that is no queue.
	if _, _, _, _, err := routes.Entry(ctx, 1, flow.Key, block); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("entry from another tenant: %v", err)
	}
	if _, _, _, _, err := routes.Entry(ctx, other.Number, flow.Key, "nothing"); err == nil {
		t.Error("entry at a block that is not there")
	}

	exits, err := routes.Exits(ctx, flow.ID, node)
	if err != nil {
		t.Fatal(err)
	}
	at := func(exten string) queue.Target {
		return queue.Target{Context: dialplan.FlowContext(other.Number), Exten: exten}
	}
	entry := dialplan.FlowEntry(flow.Key)
	want := queue.Exits{
		Nobody: at(entry + "n2"), Back: at("qback"),
		After: map[int]queue.Target{30: at(entry + "n4")},
	}
	if exits.Nobody != want.Nobody || exits.Full != (queue.Target{}) || exits.Unavailable != (queue.Target{}) || exits.Back != want.Back || !maps.Equal(exits.After, want.After) {
		t.Errorf("Exits = %+v, want %+v", exits, want)
	}
	for _, name := range []string{exits.Nobody.Exten, exits.After[30].Exten} {
		if len(compiled[name]) == 0 {
			t.Errorf("exit %q is not a compiled extension", name)
		}
	}

	if _, err := routes.Exits(ctx, flow.ID, "gone"); !errors.Is(err, queue.ErrRouteGone) {
		t.Errorf("exits of a block that is not there: %v", err)
	}
	if err := repo.DeleteFlow(ctx, other.ID, flow.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{flow.ID, "not-an-id"} {
		if _, err := routes.Exits(ctx, id, node); !errors.Is(err, queue.ErrRouteGone) || !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("exits of flow %q: %v", id, err)
		}
	}
	// A database that cannot be read says nothing about the block.
	_ = repo.Close()
	if _, err := routes.Exits(ctx, flow.ID, node); err == nil || errors.Is(err, queue.ErrRouteGone) {
		t.Errorf("exits with no database: %v", err)
	}
}

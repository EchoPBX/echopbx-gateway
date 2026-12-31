package extensions

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/queue"
)

// queueTurn is an open turn in queue q of tenant, on its own channel.
func (d *testDB) queueTurn(tenantID, queueID, channel string, state queue.TurnState) queue.Turn {
	d.t.Helper()
	id := d.value(`SELECT gen_random_uuid()::text`)
	return queue.Turn{
		ID: id, TenantID: tenantID, QueueID: queueID,
		ChannelID: channel, ChannelName: "PJSIP/echopbx_2001-0001", Caller: "8000000001",
		Priority: 1, ArrivedAt: time.Now(), State: state,
		FlowID: "flow-1", NodeID: "node-1", Fired: []int{1, 2}, AnsweredBy: "", Outcome: "",
	}
}

func TestAQueueKeepsItsSettings(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()

	saved, err := d.repo.SaveQueue(ctx, a, queue.Config{Name: "Sales", Number: "600"})
	if err != nil {
		t.Fatal(err)
	}
	if saved.ID == "" || saved.Key == 0 || saved.TenantNumber != 1 || saved.TenantID != a {
		t.Fatalf("saved identity = %+v", saved)
	}
	want := queue.Config{
		ID: saved.ID, TenantID: a, TenantNumber: 1, Key: saved.Key, Name: "Sales", Number: "600",
		Strategy: queue.StrategyRingAll, RingSeconds: 20, RetrySeconds: 5, WrapupSeconds: 10,
		MaxCallers: 0, AutopauseAfter: 0, Music: "default",
	}
	if saved != want {
		t.Fatalf("defaults = %+v, want %+v", saved, want)
	}

	list, err := d.repo.ListQueues(ctx, a)
	if err != nil || len(list) != 1 || list[0] != want {
		t.Fatalf("listed = %+v, err %v", list, err)
	}

	want.Strategy, want.RingSeconds, want.MaxCallers, want.AutopauseAfter, want.Music = queue.StrategyRoundRobin, 15, 4, 3, "hold"
	updated, err := d.repo.SaveQueue(ctx, a, want)
	if err != nil || updated != want {
		t.Fatalf("updated = %+v, err %v", updated, err)
	}

	all, err := d.repo.AllQueues(ctx)
	if err != nil || len(all) != 1 || all[0] != want {
		t.Fatalf("all queues = %+v, err %v", all, err)
	}

	if err := d.repo.DeleteQueue(ctx, a, saved.ID); err != nil {
		t.Fatal(err)
	}
	if list, _ := d.repo.ListQueues(ctx, a); len(list) != 0 {
		t.Fatalf("after delete = %+v", list)
	}
}

func TestOnlyAllowedExtensionsAreMembers(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	q, err := d.repo.SaveQueue(ctx, a, queue.Config{Name: "Support", Number: "601"})
	if err != nil {
		t.Fatal(err)
	}
	e1 := d.extension(a, "2001", "echopbx_2001")
	e2 := d.extension(a, "2002", "echopbx_2002")
	e3 := d.extension(a, "2003", "echopbx_2003")

	if err := d.repo.SetAllowed(ctx, a, q.ID, []string{e1, e2}); err != nil {
		t.Fatal(err)
	}
	members, err := d.repo.QueueMembers(ctx, q.ID)
	if err != nil || len(members) != 2 {
		t.Fatalf("members = %+v, err %v", members, err)
	}

	if err := d.repo.SetMemberState(ctx, q.ID, e2, true, true, 2); err != nil {
		t.Fatal(err)
	}

	if err := d.repo.SetAllowed(ctx, a, q.ID, []string{e2, e3}); err != nil {
		t.Fatal(err)
	}
	members, err = d.repo.QueueMembers(ctx, q.ID)
	if err != nil || len(members) != 2 {
		t.Fatalf("members after change = %+v, err %v", members, err)
	}
	var numbers []string
	for _, m := range members {
		numbers = append(numbers, m.Number)
	}
	if !slices.Equal(numbers, []string{"2002", "2003"}) {
		t.Fatalf("member numbers = %v", numbers)
	}
	if removed := d.value(`SELECT count(*)::text FROM queue_members WHERE queue_id=$1 AND extension_id=$2`, q.ID, e1); removed != "0" {
		t.Fatalf("removed extension still has %s rows", removed)
	}
	if kept := members[0]; kept.ExtensionID != e2 || !kept.Joined || !kept.Paused || kept.Missed != 2 {
		t.Fatalf("kept member lost its state: %+v", kept)
	}

	if err := d.repo.SetAllowed(ctx, a, q.ID, nil); err != nil {
		t.Fatal(err)
	}
	if members, _ := d.repo.QueueMembers(ctx, q.ID); len(members) != 0 {
		t.Fatalf("members after clearing = %+v", members)
	}
}

func TestMemberEndpointsFollowEnabledDevices(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	q, err := d.repo.SaveQueue(ctx, a, queue.Config{Name: "Front", Number: "602"})
	if err != nil {
		t.Fatal(err)
	}
	e := d.extension(a, "2001", "echopbx_2001")
	if err := d.repo.SetAllowed(ctx, a, q.ID, []string{e}); err != nil {
		t.Fatal(err)
	}

	endpoints := func() []string {
		t.Helper()
		members, err := d.repo.QueueMembers(ctx, q.ID)
		if err != nil || len(members) != 1 {
			t.Fatalf("members = %+v, err %v", members, err)
		}
		return members[0].Endpoints
	}

	// softphone_enabled is the default: only the softphone endpoint is listed.
	if got := endpoints(); !slices.Equal(got, []string{"echopbx_2001"}) {
		t.Fatalf("softphone only: endpoints = %v", got)
	}
	mustExec(t, d.migrator, `UPDATE extensions SET sip_enabled=TRUE WHERE id=$1`, e)
	if got := endpoints(); !slices.Equal(got, []string{"echopbx_2001", "echopbx_2001_sip"}) {
		t.Fatalf("both devices: endpoints = %v", got)
	}
	mustExec(t, d.migrator, `UPDATE extensions SET enabled=FALSE WHERE id=$1`, e)
	if got := endpoints(); len(got) != 0 {
		t.Fatalf("disabled extension: endpoints = %v", got)
	}
}

func TestAnotherTenantsExtensionCannotBeAllowed(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	b := d.tenant("Bravo").ID
	q, err := d.repo.SaveQueue(ctx, a, queue.Config{Name: "Sales", Number: "600"})
	if err != nil {
		t.Fatal(err)
	}
	foreign := d.extension(b, "2001", "echopbx_t002_2001")

	if err := d.repo.SetAllowed(ctx, a, q.ID, []string{foreign}); err == nil {
		t.Fatal("tenant A allowed tenant B's extension")
	}
	if n := d.value(`SELECT count(*)::text FROM queue_members`); n != "0" {
		t.Fatalf("queue_members rows = %s after rejected insert", n)
	}
}

func TestDeletingAnExtensionRemovesItFromQueues(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	q, err := d.repo.SaveQueue(ctx, a, queue.Config{Name: "Sales", Number: "600"})
	if err != nil {
		t.Fatal(err)
	}
	e := d.extension(a, "2001", "echopbx_2001")
	if err := d.repo.SetAllowed(ctx, a, q.ID, []string{e}); err != nil {
		t.Fatal(err)
	}

	mustExec(t, d.migrator, `DELETE FROM extensions WHERE id=$1`, e)
	if members, err := d.repo.QueueMembers(ctx, q.ID); err != nil || len(members) != 0 {
		t.Fatalf("members after extension delete = %+v, err %v", members, err)
	}
}

func TestOpenTurnsSurvive(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	q, err := d.repo.SaveQueue(ctx, a, queue.Config{Name: "Sales", Number: "600"})
	if err != nil {
		t.Fatal(err)
	}

	waiting := d.queueTurn(a, q.ID, "chan-waiting", queue.TurnWaiting)
	connected := d.queueTurn(a, q.ID, "chan-connected", queue.TurnConnected)
	ended := d.queueTurn(a, q.ID, "chan-ended", queue.TurnEnded)
	ended.Outcome = queue.OutcomeAnswered
	// Arrival order decides the order OpenTurns returns.
	connected.ArrivedAt = waiting.ArrivedAt.Add(time.Second)
	for _, turn := range []queue.Turn{waiting, connected, ended} {
		if err := d.repo.SaveTurn(ctx, turn); err != nil {
			t.Fatal(err)
		}
	}

	// Saving the same ID again updates the turn rather than adding one.
	waiting.State, waiting.Fired = queue.TurnBranch, []int{1, 2, 3}
	if err := d.repo.SaveTurn(ctx, waiting); err != nil {
		t.Fatal(err)
	}

	open, err := d.repo.OpenTurns(ctx)
	if err != nil || len(open) != 2 {
		t.Fatalf("open turns = %+v, err %v", open, err)
	}
	if open[0].ID != waiting.ID || open[0].State != queue.TurnBranch || !slices.Equal(open[0].Fired, []int{1, 2, 3}) {
		t.Fatalf("waiting turn = %+v", open[0])
	}
	if open[1].ID != connected.ID || open[1].State != queue.TurnConnected {
		t.Fatalf("connected turn = %+v", open[1])
	}
	if open[0].FlowID != "flow-1" || open[0].NodeID != "node-1" || open[0].Caller != "8000000001" {
		t.Fatalf("turn fields lost: %+v", open[0])
	}
}

func TestQueuesManageIsGrantedToOwnersAndAdmins(t *testing.T) {
	d := newTestDB(t).migrate()
	d.tenant("Bravo")

	granted := func(tenantNumber int, role string) string {
		return d.value(`SELECT count(*)::text FROM role_permissions p JOIN tenants t ON t.id=p.tenant_id WHERE t.number=$1 AND p.role_name=$2 AND p.permission='queues.manage'`, tenantNumber, role)
	}
	for _, role := range []string{"owner", "admin"} {
		if granted(1, role) != "1" || granted(2, role) != "1" {
			t.Fatalf("%s lacks queues.manage (default %s, new tenant %s)", role, granted(1, role), granted(2, role))
		}
	}
	if granted(2, "agent") != "0" {
		t.Fatal("agent was granted queues.manage")
	}
}

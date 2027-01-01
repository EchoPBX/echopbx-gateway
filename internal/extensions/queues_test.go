package extensions

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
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

// newQueue saves a queue of tenantID with the default settings.
func (d *testDB) newQueue(tenantID, name, number string) queue.Config {
	d.t.Helper()
	cfg := queue.DefaultConfig()
	cfg.Name, cfg.Number = name, number
	saved, err := d.repo.SaveQueue(context.Background(), tenantID, cfg)
	if err != nil {
		d.t.Fatalf("save queue %s: %v", name, err)
	}
	return saved
}

func TestAQueueKeepsItsSettings(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()

	cfg := queue.DefaultConfig()
	cfg.Name, cfg.Number = "Sales", "600"
	saved, err := d.repo.SaveQueue(ctx, a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ID == "" || saved.Key == 0 || saved.TenantNumber != 1 || saved.TenantID != a {
		t.Fatalf("saved identity = %+v", saved)
	}
	want := cfg
	want.ID, want.TenantID, want.TenantNumber, want.Key = saved.ID, a, 1, saved.Key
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

func TestZeroRetryAndWrapupSurviveARoundTrip(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()

	cfg := queue.DefaultConfig()
	cfg.Name, cfg.Number = "Quick", "603"
	cfg.RetrySeconds, cfg.WrapupSeconds = 0, 0
	saved, err := d.repo.SaveQueue(ctx, a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if saved.RetrySeconds != 0 || saved.WrapupSeconds != 0 {
		t.Fatalf("zero retry/wrapup came back as %d/%d", saved.RetrySeconds, saved.WrapupSeconds)
	}
	list, err := d.repo.ListQueues(ctx, a)
	if err != nil || len(list) != 1 || list[0] != saved {
		t.Fatalf("listed = %+v, err %v", list, err)
	}

	// Zero stored by an update survives too.
	saved.RetrySeconds = 0
	updated, err := d.repo.SaveQueue(ctx, a, saved)
	if err != nil || updated.RetrySeconds != 0 {
		t.Fatalf("updated = %+v, err %v", updated, err)
	}
}

func TestOutOfRangeValuesAreRefused(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()

	cases := []struct {
		name   string
		mutate func(*queue.Config)
	}{
		{"ring 4", func(c *queue.Config) { c.RingSeconds = 4 }},
		{"ring 121", func(c *queue.Config) { c.RingSeconds = 121 }},
		{"retry 61", func(c *queue.Config) { c.RetrySeconds = 61 }},
		{"wrapup 601", func(c *queue.Config) { c.WrapupSeconds = 601 }},
		{"max callers 1001", func(c *queue.Config) { c.MaxCallers = 1001 }},
		{"autopause 21", func(c *queue.Config) { c.AutopauseAfter = 21 }},
		{"name 81 characters", func(c *queue.Config) { c.Name = strings.Repeat("n", 81) }},
		{"number of one digit", func(c *queue.Config) { c.Number = "1" }},
		{"number of 13 digits", func(c *queue.Config) { c.Number = "1234567890123" }},
		{"number with letters", func(c *queue.Config) { c.Number = "12a" }},
		{"unknown strategy", func(c *queue.Config) { c.Strategy = "random" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := queue.DefaultConfig()
			cfg.Name, cfg.Number = "Sales", "600"
			tc.mutate(&cfg)
			if _, err := d.repo.SaveQueue(ctx, a, cfg); err == nil {
				t.Fatal("SaveQueue accepted an out-of-range value")
			}
		})
	}
	if n := d.value(`SELECT count(*)::text FROM queues`); n != "0" {
		t.Fatalf("%s queues stored after refusals", n)
	}

	// The database refuses the same values even when the Go check is bypassed.
	_, err := d.migrator.Exec(`INSERT INTO queues(tenant_id,name,number,ring_seconds) VALUES($1,'Direct','604',4)`, a)
	wantPQ(t, err, "23514")
	_, err = d.migrator.Exec(`INSERT INTO queues(tenant_id,name,number) VALUES($1,'Direct','1')`, a)
	wantPQ(t, err, "23514")
}

func TestOnlyAllowedExtensionsAreMembers(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	q := d.newQueue(a, "Support", "601")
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

func TestSetMemberStateNeedsAMember(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	q := d.newQueue(a, "Sales", "600")
	e := d.extension(a, "2001", "echopbx_2001")

	if err := d.repo.SetMemberState(ctx, q.ID, e, true, false, 0); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("state for a non-member: err = %v, want sql.ErrNoRows", err)
	}
	if n := d.value(`SELECT count(*)::text FROM queue_members`); n != "0" {
		t.Fatalf("queue_members rows = %s after refused state change", n)
	}
}

func TestMemberEndpointsFollowEnabledDevices(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	q := d.newQueue(a, "Front", "602")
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
	q := d.newQueue(a, "Sales", "600")
	foreign := d.extension(b, "2001", "echopbx_t002_2001")

	if err := d.repo.SetAllowed(ctx, a, q.ID, []string{foreign}); err == nil {
		t.Fatal("tenant A allowed tenant B's extension")
	}
	if n := d.value(`SELECT count(*)::text FROM queue_members`); n != "0" {
		t.Fatalf("queue_members rows = %s after rejected insert", n)
	}
}

func TestAnotherTenantsQueueIsNotListed(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	b := d.tenant("Bravo").ID
	qa := d.newQueue(a, "Sales", "600")

	if list, err := d.repo.ListQueues(ctx, b); err != nil || len(list) != 0 {
		t.Fatalf("tenant B lists tenant A's queue: %+v, err %v", list, err)
	}
	if err := d.repo.DeleteQueue(ctx, b, qa.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("tenant B deleted tenant A's queue: err = %v", err)
	}
	if list, _ := d.repo.ListQueues(ctx, a); len(list) != 1 {
		t.Fatalf("tenant A lost its queue: %+v", list)
	}
}

func TestDeletingAnExtensionRemovesItFromQueues(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	q := d.newQueue(a, "Sales", "600")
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
	q := d.newQueue(a, "Sales", "600")

	waiting := d.queueTurn(a, q.ID, "chan-waiting", queue.TurnWaiting)
	connected := d.queueTurn(a, q.ID, "chan-connected", queue.TurnConnected)
	ended := d.queueTurn(a, q.ID, "chan-ended", queue.TurnEnded)
	ended.Outcome = queue.OutcomeAnswered
	// Arrival order decides the order OpenTurns returns.
	connected.ArrivedAt = waiting.ArrivedAt.Add(time.Second)
	connected.MemberChannel = "leg-1"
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
	if open[1].ID != connected.ID || open[1].State != queue.TurnConnected || open[1].MemberChannel != "leg-1" {
		t.Fatalf("connected turn = %+v", open[1])
	}
	if open[0].FlowID != "flow-1" || open[0].NodeID != "node-1" || open[0].Caller != "8000000001" {
		t.Fatalf("turn fields lost: %+v", open[0])
	}
}

func TestAnotherTenantsTurnCannotBeOverwritten(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	b := d.tenant("Bravo").ID
	qa := d.newQueue(a, "Sales", "600")
	qb := d.newQueue(b, "Sales", "600")

	turn := d.queueTurn(a, qa.ID, "chan-a", queue.TurnWaiting)
	if err := d.repo.SaveTurn(ctx, turn); err != nil {
		t.Fatal(err)
	}

	// Tenant B reuses tenant A's turn ID.
	hijack := turn
	hijack.TenantID, hijack.QueueID, hijack.ChannelID = b, qb.ID, "chan-b"
	hijack.State, hijack.Outcome = queue.TurnEnded, queue.OutcomeLost
	if err := d.repo.SaveTurn(ctx, hijack); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("overwrite of another tenant's turn: err = %v, want sql.ErrNoRows", err)
	}
	if got := d.value(`SELECT state||'|'||tenant_id::text||'|'||channel_id FROM queue_turns WHERE id=$1`, turn.ID); got != "waiting|"+a+"|chan-a" {
		t.Fatalf("stored turn = %q", got)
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

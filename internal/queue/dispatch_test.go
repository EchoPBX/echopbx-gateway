package queue

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

func queueCfg(id string, s Strategy) Config {
	c := DefaultConfig()
	c.ID = id
	c.Strategy = s
	c.WrapupSeconds = 0
	return c
}

// mem is a joined member whose extension, number and single endpoint are all num.
func mem(num string) Member {
	return Member{ExtensionID: num, Number: num, Endpoints: []string{"ep" + num}, Joined: true}
}

// baseWorld has one queue "q" with the given strategy and members, every endpoint idle.
func baseWorld(s Strategy, members ...Member) World {
	w := World{
		Now:        now,
		Queues:     map[string]Config{"q": queueCfg("q", s)},
		Members:    map[string][]Member{"q": members},
		Devices:    map[string]DeviceState{},
		Ringing:    map[string]bool{},
		RetryAfter: map[string]time.Time{},
		LastRung:   map[string]string{},
		Offered:    map[string]bool{},
	}
	for _, m := range members {
		for _, ep := range m.Endpoints {
			w.Devices[ep] = DeviceNotInUse
		}
	}
	return w
}

func turn(id, queue string, priority int, arrived time.Time) Turn {
	return Turn{ID: id, QueueID: queue, Priority: priority, ArrivedAt: arrived, State: TurnWaiting}
}

// describe renders offers as "turn->ext,ext" so tests compare plain strings.
func describe(offers []Offer) []string {
	var out []string
	for _, o := range offers {
		out = append(out, fmt.Sprintf("%s->%s", o.TurnID, strings.Join(o.ExtensionIDs, ",")))
	}
	return out
}

func checkOffers(t *testing.T, w World, want []string) {
	t.Helper()
	got := describe(Dispatch(w))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("offers = %v, want %v", got, want)
	}
}

func TestHigherPriorityThenEarlierArrivalIsFirst(t *testing.T) {
	cases := []struct {
		name   string
		a, b   Turn
		winner string
	}{
		{"earlier arrival wins at equal priority",
			turn("a", "q", 0, now.Add(-2*time.Minute)), turn("b", "q", 0, now.Add(-1*time.Minute)), "a"},
		{"higher priority wins even though it arrived later",
			turn("a", "q", 0, now.Add(-2*time.Minute)), turn("b", "q", 5, now.Add(-1*time.Minute)), "b"},
		{"equal priority and arrival breaks the tie by ID",
			turn("b", "q", 0, now.Add(-1*time.Minute)), turn("a", "q", 0, now.Add(-1*time.Minute)), "a"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := baseWorld(StrategyInOrder, mem("101"))
			w.Turns = []Turn{c.a, c.b}
			checkOffers(t, w, []string{c.winner + "->101"})
		})
	}
}

func TestAMemberIsOfferedOnceWhenTwoCallersWait(t *testing.T) {
	w := baseWorld(StrategyInOrder, mem("101"))
	w.Turns = []Turn{turn("first", "q", 0, now.Add(-2*time.Minute)), turn("second", "q", 0, now.Add(-1*time.Minute))}
	checkOffers(t, w, []string{"first->101"})
	if p := Position(w, "second"); p != 2 {
		t.Fatalf("Position(second) = %d, want 2", p)
	}
}

func TestAMemberOnSeveralQueuesTakesPriorityThenLongestWait(t *testing.T) {
	cases := []struct {
		name   string
		a, b   Turn // a waits in q1, b waits in q2
		winner string
	}{
		{"higher priority caller on the other queue wins",
			turn("a", "q1", 0, now.Add(-5*time.Minute)), turn("b", "q2", 1, now.Add(-1*time.Minute)), "b"},
		{"same priority, longest wait across queues wins",
			turn("a", "q1", 0, now.Add(-1*time.Minute)), turn("b", "q2", 0, now.Add(-5*time.Minute)), "b"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := mem("101")
			w := World{
				Now:        now,
				Queues:     map[string]Config{"q1": queueCfg("q1", StrategyInOrder), "q2": queueCfg("q2", StrategyInOrder)},
				Members:    map[string][]Member{"q1": {m}, "q2": {m}},
				Turns:      []Turn{c.a, c.b},
				Devices:    map[string]DeviceState{"ep101": DeviceNotInUse},
				Ringing:    map[string]bool{},
				RetryAfter: map[string]time.Time{},
				LastRung:   map[string]string{},
				Offered:    map[string]bool{},
			}
			checkOffers(t, w, []string{c.winner + "->101"})
		})
	}
}

func TestRingAllRingsEveryFreeMemberForTheHeadOnly(t *testing.T) {
	busy := mem("103")
	cases := []struct {
		name    string
		offered map[string]bool
		ringing map[string]bool
		devices map[string]DeviceState
		want    []string
	}{
		{"head gets all free members, later callers get nothing", nil, nil, nil, []string{"h->101,102"}},
		{"head already ringing: a newly free member joins the head's ring",
			map[string]bool{"h": true}, map[string]bool{"101": true}, nil, []string{"h->102"}},
		{"a ringing later caller does not block the head",
			map[string]bool{"x": true}, map[string]bool{"101": true}, nil, []string{"h->102"}},
		{"no free member means no offer", nil, map[string]bool{"101": true, "102": true}, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := baseWorld(StrategyRingAll, mem("101"), mem("102"), busy)
			w.Devices["ep103"] = DeviceInUse
			w.Turns = []Turn{turn("h", "q", 0, now.Add(-2*time.Minute)), turn("x", "q", 0, now.Add(-1*time.Minute))}
			if c.offered != nil {
				w.Offered = c.offered
			}
			if c.ringing != nil {
				w.Ringing = c.ringing
			}
			checkOffers(t, w, c.want)
		})
	}
}

func TestQueueWithNoMembersOffersNothing(t *testing.T) {
	for _, s := range []Strategy{StrategyRingAll, StrategyInOrder, StrategyRoundRobin, StrategyLongestIdle} {
		t.Run(string(s), func(t *testing.T) {
			w := baseWorld(s)
			w.Turns = []Turn{turn("a", "q", 0, now.Add(-1*time.Minute))}
			checkOffers(t, w, nil)
			if p := Position(w, "a"); p != 1 {
				t.Fatalf("Position(a) = %d, want 1", p)
			}
		})
	}
}

func TestTurnOfUnknownQueueIsIgnored(t *testing.T) {
	w := baseWorld(StrategyInOrder, mem("101"))
	w.Turns = []Turn{
		turn("ghost", "missing", 9, now.Add(-9*time.Minute)),
		turn("a", "q", 0, now.Add(-1*time.Minute)),
	}
	checkOffers(t, w, []string{"a->101"})
	if p := Position(w, "ghost"); p != 0 {
		t.Fatalf("Position(ghost) = %d, want 0", p)
	}
}

func TestOtherStrategiesServeSeveralCallersAtOnce(t *testing.T) {
	cases := []struct {
		name     string
		strategy Strategy
		idle     map[string]time.Time // LastCallAt per member
		want     []string
	}{
		{"inorder gives the lowest number to the first caller", StrategyInOrder, nil,
			[]string{"a->101", "b->102"}},
		{"longestidle gives the longest idle member to the first caller", StrategyLongestIdle,
			map[string]time.Time{"101": now.Add(-1 * time.Hour), "102": now.Add(-2 * time.Hour)},
			[]string{"a->102", "b->101"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := baseWorld(c.strategy, mem("102"), mem("101"))
			for ext, at := range c.idle {
				for i := range w.Members["q"] {
					if w.Members["q"][i].ExtensionID == ext {
						w.Members["q"][i].LastCallAt = at
					}
				}
			}
			w.Turns = []Turn{turn("a", "q", 0, now.Add(-2*time.Minute)), turn("b", "q", 0, now.Add(-1*time.Minute))}
			checkOffers(t, w, c.want)
		})
	}
}

func TestLongestIdleRoundRobinAndInOrderPick(t *testing.T) {
	cases := []struct {
		name     string
		strategy Strategy
		members  []Member
		lastCall map[string]time.Time
		lastRung string
		want     string
	}{
		{"longestidle picks a member who never took a call first", StrategyLongestIdle,
			[]Member{mem("201"), mem("202"), mem("203")},
			map[string]time.Time{"201": now.Add(-1 * time.Hour), "203": now.Add(-2 * time.Hour)}, "", "202"},
		{"longestidle ties on never-called go to the lower number", StrategyLongestIdle,
			[]Member{mem("205"), mem("204")}, nil, "", "204"},
		{"inorder compares numbers numerically, not as text", StrategyInOrder,
			[]Member{mem("99"), mem("102"), mem("10")}, nil, "", "10"},
		{"roundrobin starts after the last member rung", StrategyRoundRobin,
			[]Member{mem("101"), mem("102"), mem("103")}, nil, "101", "102"},
		{"roundrobin wraps around to the start", StrategyRoundRobin,
			[]Member{mem("101"), mem("102"), mem("103")}, nil, "103", "101"},
		{"roundrobin with no history starts at the lowest number", StrategyRoundRobin,
			[]Member{mem("101"), mem("102"), mem("103")}, nil, "", "101"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := baseWorld(c.strategy, c.members...)
			for i := range w.Members["q"] {
				if at, ok := c.lastCall[w.Members["q"][i].ExtensionID]; ok {
					w.Members["q"][i].LastCallAt = at
				}
			}
			if c.lastRung != "" {
				w.LastRung["q"] = c.lastRung
			}
			w.Turns = []Turn{turn("a", "q", 0, now.Add(-1*time.Minute))}
			checkOffers(t, w, []string{"a->" + c.want})
		})
	}
}

func TestBusyPausedUnreachableWrappingUpAreSkipped(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(w *World)
		want   []string
	}{
		{"INUSE", func(w *World) { w.Devices["ep101"] = DeviceInUse }, nil},
		{"BUSY", func(w *World) { w.Devices["ep101"] = DeviceBusy }, nil},
		{"RINGING", func(w *World) { w.Devices["ep101"] = DeviceRinging }, nil},
		{"RINGINUSE", func(w *World) { w.Devices["ep101"] = DeviceRingInUse }, nil},
		{"ONHOLD", func(w *World) { w.Devices["ep101"] = DeviceOnHold }, nil},
		{"UNAVAILABLE", func(w *World) { w.Devices["ep101"] = DeviceUnavailable }, nil},
		{"UNKNOWN", func(w *World) { w.Devices["ep101"] = DeviceUnknown }, nil},
		{"endpoint missing from the device map", func(w *World) { delete(w.Devices, "ep101") }, nil},
		{"paused", func(w *World) { w.Members["q"][0].Paused = true }, nil},
		{"not joined", func(w *World) { w.Members["q"][0].Joined = false }, nil},
		{"already ringing", func(w *World) { w.Ringing["101"] = true }, nil},
		{"retry time still in the future", func(w *World) { w.RetryAfter["101"] = now.Add(time.Second) }, nil},
		{"wrapping up after a call", func(w *World) {
			q := w.Queues["q"]
			q.WrapupSeconds = 10
			w.Queues["q"] = q
			w.Members["q"][0].LastCallAt = now.Add(-5 * time.Second)
		}, nil},
		{"control: idle, wrap-up just over", func(w *World) {
			q := w.Queues["q"]
			q.WrapupSeconds = 10
			w.Queues["q"] = q
			w.Members["q"][0].LastCallAt = now.Add(-10 * time.Second)
		}, []string{"a->101"}},
		{"control: retry time already passed", func(w *World) {
			w.RetryAfter["101"] = now.Add(-time.Second)
		}, []string{"a->101"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := baseWorld(StrategyInOrder, mem("101"))
			w.Turns = []Turn{turn("a", "q", 0, now.Add(-1*time.Minute))}
			c.mutate(&w)
			checkOffers(t, w, c.want)
		})
	}
}

func TestAnyIdleDeviceDoesNotMakeABusyMemberFree(t *testing.T) {
	cases := []struct {
		name   string
		second DeviceState // state of ep101b; "" means missing from the map
		want   []string
	}{
		{"one idle endpoint and one INUSE is busy", DeviceInUse, nil},
		{"one idle endpoint and one ONHOLD is busy", DeviceOnHold, nil},
		{"one idle endpoint and one UNAVAILABLE is reachable", DeviceUnavailable, []string{"a->101"}},
		{"one idle endpoint and one missing is reachable", "", []string{"a->101"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := Member{ExtensionID: "101", Number: "101", Endpoints: []string{"ep101a", "ep101b"}, Joined: true}
			w := baseWorld(StrategyInOrder, m)
			w.Devices["ep101a"] = DeviceNotInUse
			if c.second == "" {
				delete(w.Devices, "ep101b")
			} else {
				w.Devices["ep101b"] = c.second
			}
			w.Turns = []Turn{turn("a", "q", 0, now.Add(-1*time.Minute))}
			checkOffers(t, w, c.want)
		})
	}
}

func TestStaffedCountsBusyButNotPausedOrUnreachable(t *testing.T) {
	cases := []struct {
		name    string
		members []Member
		mutate  func(w *World)
		want    bool
	}{
		{"busy and joined is staffed", []Member{mem("101")},
			func(w *World) { w.Devices["ep101"] = DeviceInUse }, true},
		{"wrapping up is staffed", []Member{mem("101")},
			func(w *World) {
				q := w.Queues["q"]
				q.WrapupSeconds = 10
				w.Queues["q"] = q
				w.Members["q"][0].LastCallAt = now.Add(-time.Second)
			}, true},
		{"paused is not staffed", []Member{mem("101")},
			func(w *World) { w.Members["q"][0].Paused = true }, false},
		{"unreachable is not staffed", []Member{mem("101")},
			func(w *World) { w.Devices["ep101"] = DeviceUnavailable }, false},
		{"not joined is not staffed", []Member{mem("101")},
			func(w *World) { w.Members["q"][0].Joined = false }, false},
		{"no members is not staffed", nil, func(w *World) {}, false},
		{"one paused and one busy is staffed", []Member{mem("101"), mem("102")},
			func(w *World) {
				w.Members["q"][0].Paused = true
				w.Devices["ep102"] = DeviceRinging
			}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := baseWorld(StrategyInOrder, c.members...)
			c.mutate(&w)
			if got := Staffed(w, "q"); got != c.want {
				t.Fatalf("Staffed = %v, want %v", got, c.want)
			}
		})
	}
}

func TestACallerInABranchIsStillOffered(t *testing.T) {
	cases := []struct {
		name  string
		state TurnState
		want  []string
	}{
		{"waiting is offered", TurnWaiting, []string{"a->101"}},
		{"branch is offered", TurnBranch, []string{"a->101"}},
		{"connecting is never offered", TurnConnecting, nil},
		{"connected is never offered", TurnConnected, nil},
		{"ended is never offered", TurnEnded, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := baseWorld(StrategyInOrder, mem("101"))
			tn := turn("a", "q", 0, now.Add(-1*time.Minute))
			tn.State = c.state
			w.Turns = []Turn{tn}
			checkOffers(t, w, c.want)
		})
	}
}

func TestOfferedCallerIsNotOfferedAgain(t *testing.T) {
	w := baseWorld(StrategyInOrder, mem("101"), mem("102"))
	w.Ringing["101"] = true
	w.Offered["a"] = true
	w.Turns = []Turn{turn("a", "q", 0, now.Add(-2*time.Minute)), turn("b", "q", 0, now.Add(-1*time.Minute))}
	checkOffers(t, w, []string{"b->102"})
}

func TestPositionIsOneBasedWithinQueue(t *testing.T) {
	w := baseWorld(StrategyInOrder, mem("101"))
	w.Queues["q2"] = queueCfg("q2", StrategyInOrder)
	w.Turns = []Turn{
		turn("a", "q", 0, now.Add(-3*time.Minute)),
		turn("b", "q", 1, now.Add(-1*time.Minute)),
		turn("c", "q", 0, now.Add(-2*time.Minute)),
		turn("d", "q", 0, now.Add(-1*time.Minute)),
		turn("e", "q2", 5, now.Add(-5*time.Minute)),
	}
	w.Turns[1].State = TurnBranch
	w.Turns[2].State = TurnConnecting
	want := map[string]int{"a": 2, "b": 1, "c": 0, "d": 3, "e": 1, "missing": 0}
	for id, p := range want {
		if got := Position(w, id); got != p {
			t.Errorf("Position(%s) = %d, want %d", id, got, p)
		}
	}
}

func TestDispatchIsDeterministic(t *testing.T) {
	w := baseWorld(StrategyRingAll, mem("101"), mem("102"), mem("103"))
	w.Queues["q2"] = queueCfg("q2", StrategyInOrder)
	w.Members["q2"] = []Member{mem("102"), mem("104")}
	w.Devices["ep104"] = DeviceNotInUse
	w.Turns = []Turn{
		turn("a", "q", 0, now.Add(-3*time.Minute)),
		turn("b", "q2", 0, now.Add(-2*time.Minute)),
		turn("c", "q2", 0, now.Add(-1*time.Minute)),
	}
	first := describe(Dispatch(w))
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 20; i++ {
		shuffled := w
		shuffled.Turns = append([]Turn(nil), w.Turns...)
		rng.Shuffle(len(shuffled.Turns), func(a, b int) { shuffled.Turns[a], shuffled.Turns[b] = shuffled.Turns[b], shuffled.Turns[a] })
		shuffled.Members = map[string][]Member{}
		for qid, ms := range w.Members {
			c := append([]Member(nil), ms...)
			rng.Shuffle(len(c), func(a, b int) { c[a], c[b] = c[b], c[a] })
			shuffled.Members[qid] = c
		}
		if got := describe(Dispatch(shuffled)); !reflect.DeepEqual(got, first) {
			t.Fatalf("shuffle %d = %v, first run = %v", i, got, first)
		}
	}
}

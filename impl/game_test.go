package main

import (
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"
)

var engineTestEpoch = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func engineTank(id string, x, y int, ap string) *Tank {
	return &Tank{ID: id, Name: "Tank " + id, X: x, Y: y, Alive: true, AP: ap, Health: 3, Range: 2}
}

func engineMatch(players ...*Tank) *Match {
	return &Match{Code: "test", Name: "Engine test", HostID: players[0].ID, Status: "active", Size: 7,
		Players: players, StartedAt: engineTestEpoch, Ballot: &Ballot{Votes: make(map[string]string)}, Receipts: make(map[string]Receipt)}
}

// Failed requests may add receipts, but must not change gameplay or notifications.
func engineSnapshot(t *testing.T, m *Match) string {
	t.Helper()
	copy := *m
	copy.Receipts = nil
	b, err := json.Marshal(copy)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func engineAccept(t *testing.T, m *Match, player string, o Order) Result {
	t.Helper()
	r := m.act(player, o, engineTestEpoch)
	if !r.OK {
		t.Fatalf("%s %+v rejected: %s", player, o, r.Message)
	}
	return r
}

func engineReject(t *testing.T, m *Match, player string, o Order) Result {
	t.Helper()
	before := engineSnapshot(t, m)
	r := m.act(player, o, engineTestEpoch)
	if r.OK {
		t.Fatalf("%s %+v unexpectedly accepted", player, o)
	}
	if after := engineSnapshot(t, m); after != before {
		t.Fatalf("failed order changed gameplay\nbefore: %s\nafter: %s", before, after)
	}
	return r
}

func engineAP(t *testing.T, p *Tank, want string) {
	t.Helper()
	if p.AP != want {
		t.Fatalf("%s AP = %s, want %s", p.ID, p.AP, want)
	}
}

func TestEngineStart(t *testing.T) {
	for n := 2; n <= 32; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			players := make([]*Tank, n)
			for i := range players {
				players[i] = engineTank(fmt.Sprint(i), -1, -1, "999")
			}
			m := engineMatch(players...)
			m.Status = "lobby"
			if r := m.start(engineTestEpoch); !r.OK {
				t.Fatal(r.Message)
			}
			if m.Size != 15 || m.Status != "active" || m.Day != 0 || !m.StartedAt.Equal(engineTestEpoch) || len(m.Ballot.Votes) != 0 {
				t.Fatalf("incorrect starting match: %+v", m)
			}
			seen := make(map[[2]int]bool)
			for _, p := range players {
				cell := [2]int{p.X, p.Y}
				if p.X < 0 || p.Y < 0 || p.X >= m.Size || p.Y >= m.Size || seen[cell] {
					t.Fatalf("invalid or duplicate starting cell: %v", cell)
				}
				seen[cell] = true
				if !p.Alive || p.Health != 3 || p.Range != 3 || p.AP != "0" || len(p.Events) != 0 {
					t.Fatalf("incorrect starting tank: %+v", p)
				}
			}
			if m.advance(engineTestEpoch) {
				t.Fatal("start instant granted extra income")
			}
			before := engineSnapshot(t, m)
			if m.start(engineTestEpoch).OK || engineSnapshot(t, m) != before {
				t.Fatal("repeat start accepted or changed state")
			}
		})
	}
	for _, n := range []int{0, 1, 33} {
		m := &Match{Status: "lobby", Receipts: make(map[string]Receipt)}
		for i := 0; i < n; i++ {
			m.Players = append(m.Players, engineTank(fmt.Sprint(i), 0, 0, "0"))
		}
		before := engineSnapshot(t, m)
		if m.start(engineTestEpoch).OK || engineSnapshot(t, m) != before {
			t.Fatalf("invalid roster size %d accepted or changed state", n)
		}
	}
}

// Reference 1: diagonals require two separately paid orthogonal moves.
func TestEngineReference01Movement(t *testing.T) {
	a := engineTank("A", 2, 2, "3")
	m := engineMatch(a, engineTank("B", 6, 6, "1"))
	engineReject(t, m, "A", Order{ID: "diagonal", Kind: "move", X: 3, Y: 3})
	engineAccept(t, m, "A", Order{ID: "right", Kind: "move", X: 3, Y: 2})
	engineAP(t, a, "2")
	engineAccept(t, m, "A", Order{ID: "down", Kind: "move", X: 3, Y: 3})
	engineAP(t, a, "1")
	if a.X != 3 || a.Y != 3 || len(m.PublicEvents) != 2 || !strings.Contains(m.PublicEvents[0].Text, "(2, 2)") || !strings.Contains(m.PublicEvents[0].Text, "(3, 2)") {
		t.Fatal("movement or public old/new coordinates incorrect")
	}
}

func TestEngineMovementBoundsAndOccupancy(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	minInt := -maxInt - 1
	for _, cell := range [][2]int{{-1, 0}, {0, -1}, {7, 0}, {0, 7}, {maxInt, 0}, {0, maxInt}, {minInt, 0}, {0, minInt}, {maxInt, maxInt}, {0, 0}, {2, 0}, {1, 1}, {1, 0}} {
		t.Run(fmt.Sprint(cell), func(t *testing.T) {
			m := engineMatch(engineTank("A", 0, 0, "5"), engineTank("B", 1, 0, "1"))
			engineReject(t, m, "A", Order{ID: "bad", Kind: "move", X: cell[0], Y: cell[1]})
		})
	}
	for _, pair := range [][2][2]int{{{0, 0}, {0, 1}}, {{0, 0}, {1, 0}}, {{6, 6}, {5, 6}}, {{6, 6}, {6, 5}}} {
		a := engineTank("A", pair[0][0], pair[0][1], "1")
		m := engineMatch(a, engineTank("B", 3, 3, "1"))
		engineAccept(t, m, "A", Order{ID: "edge", Kind: "move", X: pair[1][0], Y: pair[1][1]})
		if a.X != pair[1][0] || a.Y != pair[1][1] {
			t.Fatal("legal edge movement did not update coordinates")
		}
		engineAP(t, a, "0")
	}
	m := engineMatch(engineTank("A", 0, 0, "1"), engineTank("B", 1, 0, "0"), engineTank("C", 6, 6, "0"))
	engineAccept(t, m, "B", Order{ID: "resign", Kind: "resign"})
	engineAccept(t, m, "A", Order{ID: "vacated", Kind: "move", X: 1, Y: 0})
}

// Reference 2: range uses endpoint Manhattan distance, inclusively.
func TestEngineReference02RangeBoundary(t *testing.T) {
	for _, kind := range []string{"shoot", "transfer"} {
		for _, tc := range []struct {
			x, y int
			ok   bool
		}{{4, 2, true}, {3, 3, true}, {4, 4, false}, {5, 2, false}} {
			t.Run(fmt.Sprintf("%s/%d,%d", kind, tc.x, tc.y), func(t *testing.T) {
				a, b := engineTank("A", 2, 2, "2"), engineTank("B", tc.x, tc.y, "0")
				m := engineMatch(a, b, engineTank("blocker", 3, 2, "0"))
				o := Order{ID: "range", Kind: kind, TargetID: "B"}
				if tc.ok {
					engineAccept(t, m, "A", o)
					engineAP(t, a, "1")
					if kind == "shoot" && b.Health != 2 {
						t.Fatal("shot did not inflict exactly one damage")
					}
					if kind == "transfer" {
						engineAP(t, b, "1")
					}
				} else {
					engineReject(t, m, "A", o)
				}
			})
		}
	}
}

func TestEngineReference03AsymmetricTransfer(t *testing.T) {
	a, b := engineTank("A", 0, 0, "2"), engineTank("B", 4, 0, "0")
	a.Range = 4
	m := engineMatch(a, b)
	engineAccept(t, m, "A", Order{ID: "out", Kind: "transfer", TargetID: "B"})
	engineAP(t, a, "1")
	engineAP(t, b, "1")
	engineReject(t, m, "B", Order{ID: "back", Kind: "transfer", TargetID: "A"})
	engineAccept(t, m, "B", Order{ID: "closer", Kind: "move", X: 3, Y: 0})
}

func TestEngineReference04DaisyChain(t *testing.T) {
	a, b, c := engineTank("A", 0, 0, "1"), engineTank("B", 2, 0, "0"), engineTank("C", 4, 0, "0")
	m := engineMatch(a, b, c)
	engineAccept(t, m, "A", Order{ID: "ab", Kind: "transfer", TargetID: "B"})
	engineAccept(t, m, "B", Order{ID: "bc", Kind: "transfer", TargetID: "C"})
	engineAP(t, a, "0")
	engineAP(t, b, "0")
	engineAP(t, c, "1")
	engineAccept(t, m, "C", Order{ID: "cb", Kind: "transfer", TargetID: "B"})
	engineAccept(t, m, "B", Order{ID: "ba", Kind: "transfer", TargetID: "A"})
	engineAP(t, a, "1")
	engineAP(t, b, "0")
	engineAP(t, c, "0")
	if len(m.PublicEvents) != 0 {
		t.Fatal("transfer chain published events")
	}
}

func TestEngineReference05LastBlow(t *testing.T) {
	a, b, c, d := engineTank("A", 1, 2, "3"), engineTank("B", 2, 1, "3"), engineTank("C", 2, 2, "17"), engineTank("D", 3, 2, "3")
	m := engineMatch(a, b, c, d)
	for i, id := range []string{"A", "B", "D"} {
		engineAccept(t, m, id, Order{ID: "shot", Kind: "shoot", TargetID: "C"})
		if c.Health != 2-i || len(c.Events) != i+1 || c.Events[i].Text != "You took 1 damage." {
			t.Fatalf("wrong damage or attribution at hit %d: %+v", i+1, c)
		}
		if i < 2 && (!c.Alive || len(m.PublicEvents) != 0) {
			t.Fatal("nonlethal shot became public or eliminated target")
		}
	}
	if c.Alive || m.Status != "active" || len(m.PublicEvents) != 1 || m.PublicEvents[0].Text != "Tank C was eliminated. Last blow: Tank D." {
		t.Fatalf("wrong last-blow announcement: %+v", m.PublicEvents)
	}
	engineAP(t, c, "0")
	for _, p := range []*Tank{a, b, d} {
		engineAP(t, p, "2") // No reward to the killer.
		if len(p.Events) != 1 || p.Events[0].Text != "Shot Tank C: −1 AP" {
			t.Fatalf("attacker received extra health information: %+v", p.Events)
		}
	}
	engineReject(t, m, "C", Order{ID: "dead", Kind: "resign"})
	engineReject(t, m, "A", Order{ID: "dead-target", Kind: "transfer", TargetID: "C"})
	m.advance(engineTestEpoch.Add(dayLength))
	engineAP(t, c, "0")
	if len(c.Events) != 3 {
		t.Fatal("eliminated tank received income")
	}
}

// References 6 and 7 model serialization, not goroutine safety (owned by the server).
func TestEngineReference06SequentialAPUse(t *testing.T) {
	for _, firstKind := range []string{"move", "shoot"} {
		t.Run(firstKind, func(t *testing.T) {
			a, b := engineTank("A", 2, 2, "1"), engineTank("B", 2, 3, "1")
			m := engineMatch(a, b)
			move := Order{ID: "move", Kind: "move", X: 3, Y: 2}
			shot := Order{ID: "shoot", Kind: "shoot", TargetID: "B"}
			first, second := move, shot
			if firstKind == "shoot" {
				first, second = shot, move
			}
			engineAccept(t, m, "A", first)
			if r := engineReject(t, m, "A", second); r.Message != "Insufficient AP." {
				t.Fatal(r.Message)
			}
			engineAP(t, a, "0")
			engineAccept(t, m, "B", Order{ID: "income", Kind: "transfer", TargetID: "A"})
			second.ID = "new-attempt"
			engineAccept(t, m, "A", second)
			engineAP(t, a, "0")
			if a.X != 3 || a.Y != 2 || b.Health != 2 {
				t.Fatal("ordered actions did not both take effect after transfer")
			}
		})
	}
}

func TestEngineReference07SequentialLethalShots(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		t.Run(fmt.Sprint(terminal), func(t *testing.T) {
			a, b, c := engineTank("A", 1, 2, "2"), engineTank("B", 2, 1, "2"), engineTank("C", 2, 2, "9")
			c.Health = 1
			if terminal {
				b.Alive, b.Health, b.AP = false, 0, "0"
			}
			m := engineMatch(a, b, c)
			engineAccept(t, m, "A", Order{ID: "first", Kind: "shoot", TargetID: "C"})
			engineReject(t, m, "B", Order{ID: "later", Kind: "shoot", TargetID: "C"})
			if c.Alive || c.Health != 0 || m.PublicEvents[0].Text != "Tank C was eliminated. Last blow: Tank A." {
				t.Fatal("first lethal shot was not authoritative")
			}
			if terminal {
				if m.Status != "finished" || m.WinnerID != "A" {
					t.Fatal("winning shot did not finish match")
				}
			} else {
				engineAP(t, b, "2")
				engineAP(t, a, "1")
			}
		})
	}
	// A queued shot checks the target's current, not former, position.
	m := engineMatch(engineTank("A", 0, 0, "1"), engineTank("B", 2, 0, "1"))
	engineAccept(t, m, "B", Order{ID: "escape", Kind: "move", X: 3, Y: 0})
	engineReject(t, m, "A", Order{ID: "stale", Kind: "shoot", TargetID: "B"})
}

func TestEngineReference08Retry(t *testing.T) {
	a, b := engineTank("A", 0, 0, "2"), engineTank("B", 2, 0, "0")
	m := engineMatch(a, b)
	o := Order{Code: m.Code, ID: "request", Kind: "transfer", TargetID: "B"}
	want := engineAccept(t, m, "A", o)
	before := engineSnapshot(t, m)
	if got := m.act("A", o, engineTestEpoch.Add(dayLength)); got != want || engineSnapshot(t, m) != before || len(m.Receipts) != 1 {
		t.Fatal("retry repeated effects or changed its result")
	}
	engineAP(t, a, "1")
	engineAP(t, b, "1")
	changed := o
	changed.Kind = "shoot"
	engineReject(t, m, "A", changed)
	if m.Receipts["A:"+o.ID].Order != o || m.Receipts["A:"+o.ID].Result != want {
		t.Fatal("changed-payload retry replaced original receipt")
	}
	engineAccept(t, m, "B", Order{ID: o.ID, Kind: "transfer", TargetID: "A"})
	if len(m.Receipts) != 2 {
		t.Fatal("request IDs were not scoped to the player")
	}
}

func TestEngineFailedRetriesAndTerminalReceipts(t *testing.T) {
	for _, status := range []string{"finished", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			a, b := engineTank("A", 0, 0, "0"), engineTank("B", 2, 0, "1")
			m := engineMatch(a, b)
			failed := Order{ID: "failed", Kind: "move", X: 1, Y: 0}
			failure := engineReject(t, m, "A", failed)
			engineAccept(t, m, "B", Order{ID: "gift", Kind: "transfer", TargetID: "A"})
			before := engineSnapshot(t, m)
			if m.act("A", failed, engineTestEpoch) != failure || engineSnapshot(t, m) != before {
				t.Fatal("failed retry was revalidated after AP became available")
			}
			changed := failed
			changed.X = 0
			engineReject(t, m, "A", changed)
			accepted := Order{ID: "accepted", Kind: "move", X: 1, Y: 0}
			success := engineAccept(t, m, "A", accepted)
			m.Ballot = nil
			m.Status = status
			m.discardAP(engineTestEpoch)
			before = engineSnapshot(t, m)
			if m.act("A", accepted, engineTestEpoch) != success || m.act("A", failed, engineTestEpoch) != failure || engineSnapshot(t, m) != before {
				t.Fatal("terminal status prevented receipt retrieval or repeated effects")
			}
			engineReject(t, m, "A", Order{ID: "new", Kind: "resign"})
			if m.advance(engineTestEpoch.Add(3*dayLength)) || engineSnapshot(t, m) != before {
				t.Fatal("terminal match advanced")
			}
		})
	}
}

func TestEngineReference09DailyBoundary(t *testing.T) {
	a, b := engineTank("A", 0, 0, "0"), engineTank("B", 6, 6, "7")
	m := engineMatch(a, b)
	boundary := engineTestEpoch.Add(dayLength)
	if m.advance(boundary.Add(-time.Nanosecond)) || m.Day != 0 {
		t.Fatal("income granted before exact boundary")
	}
	engineAP(t, a, "0")
	if !m.advance(boundary) || m.Day != 1 {
		t.Fatal("exact boundary did not grant income")
	}
	engineAP(t, a, "1")
	engineAP(t, b, "8")
	if len(a.Events) != 1 || !a.Events[0].Time.Equal(boundary) {
		t.Fatal("income timestamp is not the boundary")
	}
	// The request handler advances before invoking act; the engine exposes both operations.
	o := Order{ID: "boundary-move", Kind: "move", X: 1, Y: 0}
	if r := m.act("A", o, boundary); !r.OK {
		t.Fatal(r.Message)
	}
	before := engineSnapshot(t, m)
	if m.advance(boundary) || !m.act("A", o, boundary).OK || engineSnapshot(t, m) != before {
		t.Fatal("boundary reconnect/retry duplicated income or action")
	}
	if !m.advance(engineTestEpoch.Add(4*dayLength+time.Hour)) || m.Day != 4 {
		t.Fatal("outage catchup missed boundaries")
	}
	engineAP(t, a, "3")
	engineAP(t, b, "11")
	for i, e := range b.Events {
		if e.ID != i+1 || e.Text != fmt.Sprintf("Day %d income: +1 AP", i+1) || !e.Time.Equal(engineTestEpoch.Add(time.Duration(i+1)*dayLength)) {
			t.Fatalf("catchup not chronological: %+v", b.Events)
		}
	}
	if m.advance(engineTestEpoch.Add(4*dayLength + time.Hour)) {
		t.Fatal("catchup repeated")
	}
}

func TestEngineReference10PauseResume(t *testing.T) {
	m := engineMatch(engineTank("A", 0, 0, "0"), engineTank("B", 6, 6, "0"))
	pause := engineTestEpoch.Add(22 * time.Hour)
	m.advance(pause)
	m.Status = "paused"
	resume := pause.Add(10 * time.Hour)
	if !m.advance(resume) || m.Day != 1 || m.Ballot.Day != 0 {
		t.Fatal("paused boundary did not advance day without closing the ballot")
	}
	boundary := engineTestEpoch.Add(2 * dayLength)
	v := m.view("A", resume)
	if v.Day != 1 || v.RemainingSeconds != 16*3600 || v.NextBoundary == nil || !v.NextBoundary.Equal(boundary) {
		t.Fatalf("wrong paused timer: %+v", v)
	}
	engineReject(t, m, "A", Order{ID: "paused-resign", Kind: "resign"})
	m.Status = "active"
	if m.advance(boundary.Add(-time.Nanosecond)) || !m.advance(boundary) || m.Day != 2 || m.Ballot.Day != 2 {
		t.Fatal("resumed boundary was not exact")
	}
	for _, p := range m.Players {
		engineAP(t, p, "1")
		if len(p.Events) != 1 || !p.Events[0].Time.Equal(boundary) {
			t.Fatal("paused wall time generated income or wrong timestamp")
		}
	}
	// A second pause skips every crossed boundary without back pay.
	pause = boundary.Add(time.Hour)
	m.Status = "paused"
	resume = pause.Add(5 * dayLength)
	if !m.advance(resume) || m.Day != 7 || m.Ballot.Day != 2 || m.view("", resume).RemainingSeconds != 23*3600 {
		t.Fatal("second pause changed the schedule or ballot")
	}
	m.Status = "active"
	if !m.advance(resume.Add(23*time.Hour)) || m.Day != 8 || m.Ballot.Day != 8 {
		t.Fatal("second resumed boundary missed")
	}
	engineAP(t, m.player("A"), "2")
}

func TestEngineReference11Resignation(t *testing.T) {
	for _, ap := range []string{"0", "123456789012345678901234567890"} {
		t.Run(ap, func(t *testing.T) {
			a, b, c := engineTank("A", 0, 0, ap), engineTank("B", 1, 0, "2"), engineTank("C", 6, 6, "3")
			m := engineMatch(a, b, c)
			o := Order{ID: "resign", Kind: "resign"}
			r := engineAccept(t, m, "A", o)
			if a.Alive || a.Health != 0 || a.X != 0 || a.Y != 0 || m.Status != "active" || m.WinnerID != "" || m.PublicEvents[0].Text != "Tank A resigned." {
				t.Fatal("resignation did not eliminate without attacker")
			}
			engineAP(t, a, "0")
			engineAP(t, b, "2")
			engineAP(t, c, "3")
			before := engineSnapshot(t, m)
			if m.act("A", o, engineTestEpoch) != r || engineSnapshot(t, m) != before {
				t.Fatal("eliminated player could not retrieve resignation receipt")
			}
			engineReject(t, m, "A", Order{ID: "again", Kind: "resign"})
			engineAccept(t, m, "B", Order{ID: "vacated", Kind: "move", X: 0, Y: 0})
			engineAccept(t, m, "B", Order{ID: "last-resign", Kind: "resign"})
			if m.Status != "finished" || m.WinnerID != "C" || m.Ballot != nil || m.PublicEvents[len(m.PublicEvents)-1].Text != "Tank C wins!" {
				t.Fatal("two-player resignation did not finish with a winner")
			}
			engineReject(t, m, "C", Order{ID: "winner-resign", Kind: "resign"})
			before = engineSnapshot(t, m)
			if m.advance(engineTestEpoch.Add(dayLength)) || engineSnapshot(t, m) != before {
				t.Fatal("finished match received income")
			}
		})
	}
}

func TestEngineReference12PrivateRangeAndUpgradeCap(t *testing.T) {
	a, b := engineTank("A", 0, 0, "4"), engineTank("B", 3, 0, "1")
	m := engineMatch(a, b)
	observer, other := m.view("spectator", engineTestEpoch), m.view("B", engineTestEpoch)
	engineReject(t, m, "A", Order{ID: "too-far", Kind: "transfer", TargetID: "B"})
	engineAccept(t, m, "A", Order{ID: "upgrade", Kind: "upgrade"})
	engineAP(t, a, "2")
	if a.Range != 3 || a.X != 0 || a.Y != 0 || !reflect.DeepEqual(observer, m.view("spectator", engineTestEpoch)) || !reflect.DeepEqual(other, m.view("B", engineTestEpoch)) {
		t.Fatal("upgrade changed movement or disclosed a private event/range")
	}
	engineAccept(t, m, "A", Order{ID: "now-in-range", Kind: "transfer", TargetID: "B"})
	engineAccept(t, m, "A", Order{ID: "now-shoot", Kind: "shoot", TargetID: "B"})
	engineAP(t, a, "0")
	engineReject(t, m, "A", Order{ID: "cannot-pay", Kind: "upgrade"})
	a.AP, a.Range = "5", 4
	engineAccept(t, m, "A", Order{ID: "cap", Kind: "upgrade"})
	engineAP(t, a, "3")
	if a.Range != 5 {
		t.Fatal("range did not reach five")
	}
	engineReject(t, m, "A", Order{ID: "over-cap", Kind: "upgrade"})
	a.AP, a.Range = "1", 2
	engineReject(t, m, "A", Order{ID: "one-ap", Kind: "upgrade"})
}

func TestEngineInvalidActionsAndTargets(t *testing.T) {
	for _, kind := range []string{"shoot", "transfer"} {
		for _, target := range []string{"A", "dead", "outside-match", ""} {
			m := engineMatch(engineTank("A", 0, 0, "10"), engineTank("B", 1, 0, "10"), engineTank("dead", 0, 1, "0"))
			m.player("dead").Alive, m.player("dead").Health = false, 0
			engineReject(t, m, "A", Order{ID: kind + target, Kind: kind, TargetID: target})
		}
	}
	for _, kind := range []string{"pass", "heal", "jury", "unknown", ""} {
		m := engineMatch(engineTank("A", 0, 0, "10"), engineTank("B", 1, 0, "10"))
		engineReject(t, m, "A", Order{ID: "unknown", Kind: kind})
	}
	m := engineMatch(engineTank("A", 0, 0, "10"), engineTank("B", 1, 0, "10"))
	engineReject(t, m, "outsider", Order{ID: "outsider", Kind: "move", X: 0, Y: 1})
	for _, status := range []string{"lobby", "paused", "finished", "cancelled"} {
		m.Status = status
		for _, kind := range []string{"move", "shoot", "transfer", "upgrade", "resign"} {
			engineReject(t, m, "A", Order{ID: status + kind, Kind: kind, X: 0, Y: 1, TargetID: "B"})
		}
	}
	// A range failure must not distinguish different positive target health values.
	var failure Result
	for health := 1; health <= 3; health++ {
		m := engineMatch(engineTank("A", 0, 0, "1"), engineTank("B", 6, 6, "999"))
		m.player("B").Health = health
		r := engineReject(t, m, "A", Order{ID: "range", Kind: "shoot", TargetID: "B"})
		if health > 1 && r != failure {
			t.Fatal("failure disclosed target health")
		}
		failure = r
	}
}

func TestEngineAPExactBigIntegers(t *testing.T) {
	for _, balance := range []string{"9223372036854775807", "18446744073709551615", "999999999999999999999999999999999999999999999999999999999999999999"} {
		t.Run(balance, func(t *testing.T) {
			a, b := engineTank("A", 0, 0, balance), engineTank("B", 2, 0, balance)
			m := engineMatch(a, b)
			base, _ := new(big.Int).SetString(balance, 10)
			want := func(delta int64) string { return new(big.Int).Add(base, big.NewInt(delta)).String() }
			if !canPay(a, 2) || !m.advance(engineTestEpoch.Add(3*dayLength)) {
				t.Fatal("large AP cannot pay or receive income")
			}
			engineAP(t, a, want(3))
			engineAP(t, b, want(3))
			engineAccept(t, m, "A", Order{ID: "transfer", Kind: "transfer", TargetID: "B"})
			engineAP(t, a, want(2))
			engineAP(t, b, want(4))
			engineAccept(t, m, "A", Order{ID: "upgrade", Kind: "upgrade"})
			engineAP(t, a, balance)
			engineAccept(t, m, "A", Order{ID: "shot", Kind: "shoot", TargetID: "B"})
			engineAccept(t, m, "A", Order{ID: "move", Kind: "move", X: 0, Y: 1})
			engineAP(t, a, want(-2))
			v := m.view("A", engineTestEpoch.Add(3*dayLength))
			if v.You == nil || v.You.AP != want(-2) {
				t.Fatal("view lost exact large AP balance")
			}
		})
	}
}

func engineCheckViewJSON(t *testing.T, m *Match, viewer string) {
	t.Helper()
	b, err := json.Marshal(m.view(viewer, engineTestEpoch))
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(b, &obj); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"boardSize": true, "rollover": true, "preparing": true, "code": true, "name": true, "status": true, "hostId": true, "size": true, "day": true, "remainingSeconds": true, "nextBoundary": true, "players": true, "you": true, "publicEvents": true, "privateEvents": true, "winnerId": true}
	if p := m.player(viewer); p != nil && !p.Alive && m.Ballot != nil {
		allowed["jury"] = true
		if obj["jury"] == nil {
			t.Fatal("eliminated player did not receive the current ballot")
		}
	}
	for key := range obj {
		if !allowed[key] {
			t.Fatalf("view exposed unexpected field %q (audit, receipts, or global counter): %s", key, b)
		}
	}
	var players []map[string]json.RawMessage
	if err := json.Unmarshal(obj["players"], &players); err != nil {
		t.Fatal(err)
	}
	if len(players) != len(m.Players) {
		t.Fatal("public roster missing tanks")
	}
	for _, p := range players {
		if len(p) != 6 || p["appearance"] == nil || p["id"] == nil || p["name"] == nil || p["x"] == nil || p["y"] == nil || p["alive"] == nil || p["health"] != nil {
			t.Fatalf("public tank has incorrect fields or health: %s", b)
		}
	}
	owner := m.player(viewer)
	if owner == nil {
		if obj["you"] != nil || string(obj["privateEvents"]) != "[]" {
			t.Fatalf("spectator received secrets: %s", b)
		}
	} else {
		var own OwnTank
		if err := json.Unmarshal(obj["you"], &own); err != nil {
			t.Fatal(err)
		}
		if own.ID != owner.ID || own.AP != owner.AP || own.Health != owner.Health || own.Range != owner.Range {
			t.Fatal("owner did not receive precisely their own resources")
		}
		var events []Event
		if err := json.Unmarshal(obj["privateEvents"], &events); err != nil {
			t.Fatal(err)
		}
		if len(events) != len(owner.Events) || (len(events) > 0 && !reflect.DeepEqual(events, owner.Events)) {
			t.Fatal("view received another player's private events")
		}
	}
	for _, secret := range []string{"SERVER-ONLY-AUDIT", "SERVER-ONLY-RECEIPT"} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("server-only data leaked: %s", b)
		}
	}
}

func TestEngineViewSecrecyAndPublicEventNumbering(t *testing.T) {
	a, b, c := engineTank("A", 0, 0, "17"), engineTank("B", 2, 0, "23"), engineTank("C", 6, 6, "31")
	m := engineMatch(a, b, c)
	emit(&m.Audit, "SERVER-ONLY-AUDIT", engineTestEpoch)
	m.Receipts["server:secret"] = Receipt{Order: Order{ID: "SERVER-ONLY-RECEIPT"}}
	baseline := m.view("spectator", engineTestEpoch)
	uninvolved := m.view("C", engineTestEpoch)
	engineAccept(t, m, "A", Order{ID: "upgrade", Kind: "upgrade"})
	engineAccept(t, m, "A", Order{ID: "transfer", Kind: "transfer", TargetID: "B"})
	if !reflect.DeepEqual(baseline, m.view("spectator", engineTestEpoch)) || !reflect.DeepEqual(uninvolved, m.view("C", engineTestEpoch)) {
		t.Fatal("hidden actions exposed an event, timestamp, balance, or public counter")
	}
	engineAccept(t, m, "A", Order{ID: "shot", Kind: "shoot", TargetID: "B"})
	if !reflect.DeepEqual(baseline, m.view("spectator", engineTestEpoch)) || !reflect.DeepEqual(uninvolved, m.view("C", engineTestEpoch)) {
		t.Fatal("nonlethal shot changed an uninvolved viewer's state")
	}
	if len(a.Events) != 3 || a.Events[1].Text != "Transferred 1 AP to Tank B." || len(b.Events) != 2 || b.Events[0].Text != "Received 1 AP from Tank A." || b.Events[1].Text != "You took 1 damage." {
		t.Fatal("private participant notifications contain wrong identity/amount/attribution")
	}
	for _, viewer := range []string{"A", "B", "C", "spectator"} {
		engineCheckViewJSON(t, m, viewer)
	}
	engineAccept(t, m, "A", Order{ID: "public-move", Kind: "move", X: 0, Y: 1})
	if len(m.PublicEvents) != 1 || m.PublicEvents[0].ID != 1 {
		t.Fatal("public event numbering counted hidden actions")
	}
	engineAccept(t, m, "A", Order{ID: "shot2", Kind: "shoot", TargetID: "B"})
	engineReject(t, m, "C", Order{ID: "far", Kind: "shoot", TargetID: "A"})
	engineAccept(t, m, "A", Order{ID: "shot3", Kind: "shoot", TargetID: "B"})
	if len(m.PublicEvents) != 2 || m.PublicEvents[1].ID != 2 {
		t.Fatal("public numbering included hidden or failed actions")
	}
	for _, viewer := range []string{"A", "B", "C", "spectator"} {
		engineCheckViewJSON(t, m, viewer)
	}
	// Completion never reveals histories to an eliminated player or spectator.
	engineAccept(t, m, "C", Order{ID: "finish", Kind: "resign"})
	if m.Status != "finished" {
		t.Fatal("fixture did not finish")
	}
	for _, status := range []string{"finished", "cancelled"} {
		m.Status = status
		for _, viewer := range []string{"A", "B", "C", "spectator"} {
			engineCheckViewJSON(t, m, viewer)
		}
	}
}

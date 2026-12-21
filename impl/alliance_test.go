package main

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestLobbyDensityRecommendation(t *testing.T) {
	m := engineMatch(engineTank("host", 0, 0, "0"))
	m.Status, m.Size = "lobby", 0
	for _, tc := range []struct{ count, side int }{{1, 6}, {2, 6}, {5, 9}, {10, 13}, {14, 15}, {20, 18}, {32, 23}, {3, 7}} {
		for len(m.Players) < tc.count {
			m.Players = append(m.Players, engineTank(fmt.Sprint(len(m.Players)), 0, 0, "0"))
		}
		m.Players = m.Players[:tc.count]
		if got := m.view("host", engineTestEpoch).RecommendedSide; got != tc.side || m.Size != 0 {
			t.Fatalf("%d players: got %d, want %d without locking the board", tc.count, got, tc.side)
		}
	}
	if m.view("1", engineTestEpoch).RecommendedSide != 0 {
		t.Fatal("non-host received lobby controls")
	}
	if !m.startWithSettings(engineTestEpoch, Settings{12, "22:00"}).OK || m.Size != 12 || m.view("host", engineTestEpoch).RecommendedSide != 0 {
		t.Fatal("manual board size must win at start")
	}
}

func TestPreparationAndRollover(t *testing.T) {
	for _, tc := range []struct {
		clock string
		wait  time.Duration
	}{
		{"", 18*time.Hour + 55*time.Minute + 55*time.Second},
		{"03:05", 55 * time.Second},
		{"03:04", dayLength - 5*time.Second},
	} {
		m := engineMatch(engineTank("A", 0, 0, "0"), engineTank("B", 1, 0, "0"))
		m.Status, m.BoardSize, m.Rollover = "lobby", 12, tc.clock
		if r := m.start(engineTestEpoch); !r.OK || m.Size != 12 {
			t.Fatal(r)
		}
		first := engineTestEpoch.Add(tc.wait)
		v := m.view("A", engineTestEpoch)
		if !v.Preparing || !v.NextBoundary.Equal(first) || v.You.AP != "0" || m.advance(first.Add(-1)) {
			t.Fatalf("incorrect preparation: %+v", v)
		}
		engineReject(t, m, "A", Order{Kind: "upgrade", ID: "early"})
		m.advance(first)
		if m.view("A", first).Preparing || m.Day != 1 || !m.boundary(2).Equal(first.Add(dayLength)) {
			t.Fatal("first rollover did not end preparation")
		}
		engineAP(t, m.player("A"), "1")
		m.advance(first.Add(2 * dayLength))
		engineAP(t, m.player("B"), "3")
	}
}

func TestCreateSettings(t *testing.T) {
	a, store := testApp(t)
	for _, s := range []Settings{{4, "22:00"}, {31, "22:00"}, {15, "24:00"}, {15, "2:00"}, {15, "22:60"}, {16, "08:15"}} {
		w := request(t, a, "POST", "/api/create", map[string]any{"name": "A", "matchName": "Test", "boardSize": s.BoardSize, "rollover": s.Rollover}, testUser(&a.db, a.now()))
		if s.BoardSize != 16 {
			if w.Code != 400 {
				t.Fatalf("accepted invalid settings: %+v", s)
			}
			continue
		}
		var reply struct{ Code string }
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
			t.Fatal("valid settings rejected")
		}
		reloaded, err := newApp(store, false)
		if err != nil || reloaded.db.Matches[reply.Code].Settings != s {
			t.Fatalf("settings did not survive restart: %v", err)
		}
	}
}

func TestHostLocksSettingsOnlyOnSuccessfulStart(t *testing.T) {
	a, store := testApp(t)
	host := testUser(&a.db, a.now())
	w := request(t, a, "POST", "/api/create", map[string]any{"name": "Host", "matchName": "Draft", "boardSize": 5}, host)
	var lobby struct{ Code string }
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &lobby) != nil {
		t.Fatal("create failed")
	}
	guest := testUser(&a.db, a.now())
	for i := 1; i <= 25; i++ {
		if i > 1 {
			guest = testUser(&a.db, a.now())
		}
		w = request(t, a, "POST", "/api/join", map[string]string{"code": lobby.Code, "name": fmt.Sprint(i)}, guest)
		if w.Code != 201 {
			t.Fatalf("draft size blocked player %d", i+1)
		}
	}
	start := map[string]any{"code": lobby.Code, "kind": "start", "boardSize": 8, "rollover": "09:45"}
	if request(t, a, "POST", "/api/manage", start, guest).Code != 403 {
		t.Fatal("non-host could start")
	}
	for _, settings := range []Settings{{5, "09:45"}, {0, "09:45"}, {8, "25:00"}, {8, ""}} {
		start["boardSize"], start["rollover"] = settings.BoardSize, settings.Rollover
		request(t, a, "POST", "/api/manage", start, host)
		m := a.db.Matches[lobby.Code]
		if m.Status != "lobby" || m.Size != 0 || m.Settings != (Settings{5, "22:00"}) {
			t.Fatalf("invalid start changed lobby: %+v", settings)
		}
	}
	reloaded, err := newApp(store, false)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.now = a.now
	start["boardSize"], start["rollover"] = 8, "09:45"
	request(t, reloaded, "POST", "/api/manage", start, host)
	start["boardSize"], start["rollover"] = 9, "14:00"
	request(t, reloaded, "POST", "/api/manage", start, host)
	m := reloaded.db.Matches[lobby.Code]
	if m.Status != "active" || m.Size != 8 || m.Rollover != "09:45" || !m.boundary(1).Equal(a.now().Add(585*time.Minute)) {
		t.Fatal("start did not lock the chosen board and schedule")
	}
}

func TestImmediateJuryAndStacking(t *testing.T) {
	a, b := engineTank("A", 0, 0, "0"), engineTank("B", 1, 0, "0")
	m := engineMatch(a, b)
	for i := 0; i < 10; i++ {
		p := engineTank(fmt.Sprint(i), i%7, 1+i/7, "0")
		m.Players = append(m.Players, p)
		engineAccept(t, m, p.ID, Order{ID: "exit", Kind: "resign"})
		target := a.ID
		if i >= 7 {
			target = b.ID
		}
		engineAccept(t, m, p.ID, Order{ID: "support", Kind: "vote", TargetID: target})
	}
	m.advance(engineTestEpoch.Add(dayLength))
	engineAP(t, a, "3") // Seven votes: two bonuses plus daily income.
	engineAP(t, b, "2")
	if a.Events[0].Text != "Jury award: +2 AP" {
		t.Fatal("incorrect private award")
	}
	if h := m.JuryHistory; len(h) != 1 || h[0].Awards[a.ID] != 2 || h[0].Awards[b.ID] != 1 {
		t.Fatal("multiple recipients or stacked awards missing from history")
	}
}

func TestJuryHistoryFreezesEligibilityAtClose(t *testing.T) {
	m := engineMatch(engineTank("A", 0, 0, "0"), engineTank("B", 1, 0, "0"),
		engineTank("C", 2, 0, "0"), engineTank("D", 3, 0, "0"), engineTank("E", 4, 0, "0"))
	engineAccept(t, m, "A", Order{ID: "exit", Kind: "resign"})
	engineAccept(t, m, "A", Order{ID: "vote", Kind: "vote", TargetID: "B"})
	engineAccept(t, m, "B", Order{ID: "exit", Kind: "resign"})
	m.advance(engineTestEpoch.Add(dayLength))
	engineAccept(t, m, "C", Order{ID: "exit", Kind: "resign"})
	v := m.view("C", engineTestEpoch.Add(dayLength))
	if len(v.JuryHistory) != 1 || len(v.JuryHistory[0].Awards) != 0 {
		t.Fatal("missing history or invalid bonus")
	}
	votes := v.JuryHistory[0].Votes
	if target, ok := votes["B"]; !ok || target != "" || votes["A"] != "B" || len(votes) != 2 {
		t.Fatal("expected eliminated target, abstention and no retroactive eligibility")
	}
	m.eliminate(m.player("D"), nil, engineTestEpoch.Add(dayLength))
	if finished := m.view("C", engineTestEpoch.Add(dayLength)); finished.JuryHistory != nil || finished.Jury != nil {
		t.Fatal("terminal view leaked the jury history")
	}
}

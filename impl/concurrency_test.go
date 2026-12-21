package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Only setup bypasses HTTP. All concurrent actions use the real handlers,
// account cookies, state publication and SSE connections on a loopback server.
type arena struct {
	app     *App
	server  *httptest.Server
	cookies []*http.Cookie
	clock   atomic.Int64
}

const matchA = "AAAAAAAAAAAA"
const matchB = "BBBBBBBBBBBB"

func newArena(t testing.TB, count int, codes ...string) *arena {
	t.Helper()
	a, err := newApp(&memoryStore{}, false)
	if err != nil {
		t.Fatal(err)
	}
	x := &arena{app: a}
	x.clock.Store(engineTestEpoch.UnixNano())
	a.now = func() time.Time { return time.Unix(0, x.clock.Load()).UTC() }
	for range count {
		x.cookies = append(x.cookies, testUser(&a.db, a.now()))
	}
	for _, code := range codes {
		var players []*Tank
		for i, cookie := range x.cookies {
			id := fmt.Sprintf("%s-%02d", code, i)
			p := engineTank(id, i%8, 2*(i/8), "0")
			p.Appearance = defaultAppearance(players)
			players = append(players, p)
			a.db.Users[a.db.Sessions[digest(cookie.Value)].User].Matches[code] = id
		}
		m := engineMatch(players...)
		m.Code, m.Size, m.Settings = code, 15, Settings{15, "22:00"}
		a.db.Matches[code] = m
	}
	x.server = httptest.NewServer(a.handler())
	t.Cleanup(x.server.Close)
	return x
}

func (x *arena) post(ctx context.Context, player int, path string, payload any, wantStatus int, dst any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, "POST", x.server.URL+"/api/"+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Tank-Tactics", "1")
	r.AddCookie(x.cookies[player])
	res, err := x.server.Client().Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if wantStatus == 0 {
		// A join racing the start can legitimately land on either side.
		if res.StatusCode == http.StatusConflict {
			_, err = io.Copy(io.Discard, res.Body)
			return err
		}
		wantStatus = http.StatusCreated
	}
	if res.StatusCode != wantStatus {
		return fmt.Errorf("%s player %d: HTTP %d, expected %d", path, player, res.StatusCode, wantStatus)
	}
	if dst == nil {
		_, err = io.Copy(io.Discard, res.Body)
		return err
	}
	return json.NewDecoder(res.Body).Decode(dst)
}

func (x *arena) order(ctx context.Context, i int, o Order, want bool) error {
	var r Result
	if err := x.post(ctx, i, "action", o, 200, &r); err != nil {
		return err
	}
	if r.OK != want {
		return fmt.Errorf("player %d %s: got %+v, want ok=%v", i, o.Kind, r, want)
	}
	return nil
}

func (x *arena) manage(ctx context.Context, i int, code, kind string) error {
	var r Result
	if err := x.post(ctx, i, "manage", map[string]string{"code": code, "kind": kind}, 200, &r); err != nil {
		return err
	}
	if !r.OK {
		return fmt.Errorf("%s: %s", kind, r.Message)
	}
	return nil
}

// Release every worker from the same barrier. Bound the entire batch, not
// just each individual HTTP read, including cases where a worker stalls.
func burst(t testing.TB, n int, fn func(context.Context, int) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	start := make(chan struct{})
	done := make(chan error, n)
	var ready sync.WaitGroup
	ready.Add(n)
	for i := range n {
		go func() {
			ready.Done()
			<-start
			done <- fn(ctx, i)
		}()
	}
	ready.Wait()
	close(start)
	var first error
	for i := range n {
		select {
		case err := <-done:
			if first == nil && err != nil {
				first = err
			}
		case <-ctx.Done():
			t.Fatalf("burst timed out after %d of %d responses", i, n)
		}
	}
	if first != nil {
		t.Fatal(first)
	}
}

// Replay frames independently of viewEvent. Pause is a public fence sent
// after all writes: no assumption about frame count or coalescing is needed.
type replica struct {
	stream eventReader
	view   View
}

func observe(t *testing.T, x *arena, code string, cookie *http.Cookie) *replica {
	t.Helper()
	r := &replica{stream: subscribe(t, x.server, code, cookie)}
	if err := json.Unmarshal([]byte(r.stream.read(t, "snapshot")), &r.view); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *replica) converge(t *testing.T, want View) {
	t.Helper()
	for r.view.Status != want.Status {
		frame := r.stream.read(t, "update")
		var patch struct {
			ChangedPlayers    []PublicTank   `json:"changedPlayers"`
			AppendPublic      []Event        `json:"appendPublic"`
			AppendPrivate     []Event        `json:"appendPrivate"`
			AppendJuryHistory []ClosedBallot `json:"appendJuryHistory"`
			*View
		}
		patch.View = &r.view
		decoder := json.NewDecoder(strings.NewReader(frame))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&patch); err != nil {
			t.Fatal(err)
		}
		for _, changed := range patch.ChangedPlayers {
			for j, p := range r.view.Players {
				if p.ID == changed.ID {
					r.view.Players[j] = changed
					break
				}
			}
		}
		r.view.PublicEvents = append(r.view.PublicEvents, patch.AppendPublic...)
		r.view.PrivateEvents = append(r.view.PrivateEvents, patch.AppendPrivate...)
		r.view.JuryHistory = append(r.view.JuryHistory, patch.AppendJuryHistory...)
		if want.You == nil && (r.view.You != nil || len(r.view.PrivateEvents) != 0) || want.Jury == nil && (r.view.Jury != nil || len(r.view.JuryHistory) != 0) {
			t.Fatal("unauthorized private frame")
		}
		if len(r.view.PrivateEvents) > len(want.PrivateEvents) || !reflect.DeepEqual(r.view.PrivateEvents, want.PrivateEvents[:len(r.view.PrivateEvents)]) {
			t.Fatal("private history diverged or crossed viewers")
		}
	}
	if !reflect.DeepEqual(r.view, want) {
		t.Fatalf("SSE replica differs from authorized snapshot: day %d/%d, players %d/%d, public %d/%d, private %d/%d", r.view.Day, want.Day, len(r.view.Players), len(want.Players), len(r.view.PublicEvents), len(want.PublicEvents), len(r.view.PrivateEvents), len(want.PrivateEvents))
	}
}

func (x *arena) pause(t *testing.T, code string) *Match {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := x.manage(ctx, 0, code, "pause"); err != nil {
		t.Fatal(err)
	}
	x.app.mu.Lock()
	defer x.app.mu.Unlock()
	if err := validateDatabase(x.app.db); err != nil {
		t.Fatal(err)
	}
	return x.app.db.Matches[code]
}

func TestConcurrentRolloverRush(t *testing.T) {
	x := newArena(t, 32, matchA)
	m := x.app.db.Matches[matchA]
	boundary := m.boundary(1)
	x.clock.Store(boundary.Add(-time.Nanosecond).UnixNano())
	clients := make([]*replica, 32)
	for i, cookie := range x.cookies {
		clients[i] = observe(t, x, matchA, cookie)
	}
	spectator := observe(t, x, matchA, nil)
	otherTab := observe(t, x, matchA, x.cookies[0])
	move := func(i int, id string) Order {
		return Order{Code: matchA, ID: id, Kind: "move", X: i % 8, Y: 2*(i/8) + 1}
	}
	burst(t, 32, func(ctx context.Context, i int) error {
		return x.order(ctx, i, move(i, "early"), false)
	})
	// Race the scheduler with two copies of every player's request, and replay
	// the previous rejected orders. Only the new order can use the income.
	burst(t, 97, func(ctx context.Context, i int) error {
		x.clock.Store(boundary.UnixNano())
		if i == 96 {
			x.app.mu.Lock()
			defer x.app.mu.Unlock()
			return x.app.tickAt(boundary)
		}
		if i >= 64 {
			return x.order(ctx, i%32, move(i%32, "early"), false)
		}
		return x.order(ctx, i%32, move(i%32, "now"), true)
	})
	final := x.pause(t, matchA)
	if final.Day != 1 || len(final.Receipts) != 64 || len(final.PublicEvents) != 33 {
		t.Fatal("duplicate or missing boundary, order receipt or public event")
	}
	for i, p := range final.Players {
		if p.AP != "0" || p.Y != move(i, "").Y || len(p.Events) != 2 || p.Events[0].Text != "Day 1 income: +1 AP" || p.Events[1].Text != "Moved: −1 AP" {
			t.Fatalf("player %d income/spend not exactly once", i)
		}
		clients[i].converge(t, final.view(p.ID, boundary))
	}
	otherTab.converge(t, final.view(final.HostID, boundary))
	spectator.converge(t, final.view("", boundary))
}

func TestConcurrentMixedVisibilityAndMatchIsolation(t *testing.T) {
	x := newArena(t, 32, matchA, matchB)
	codes := []string{matchA, matchB}
	var clients [2][33]*replica
	for _, code := range codes {
		for _, p := range x.app.db.Matches[code].Players {
			p.AP = "4"
		}
	}
	for j, code := range codes {
		for i, cookie := range x.cookies {
			clients[j][i] = observe(t, x, code, cookie)
		}
		clients[j][32] = observe(t, x, code, nil)
	}
	burst(t, 64, func(ctx context.Context, n int) error {
		code, i := codes[n/32], n%32
		o := Order{ID: "same-id", Code: code}
		switch i % 4 {
		case 0:
			o.Kind, o.TargetID = "transfer", fmt.Sprintf("%s-%02d", code, i+1)
		case 1:
			o.Kind = "upgrade"
		case 2:
			o.Kind, o.TargetID = "shoot", fmt.Sprintf("%s-%02d", code, i-1)
		case 3:
			o.Kind, o.X, o.Y = "move", i%8, 2*(i/8)+1
		}
		return x.order(ctx, i, o, true)
	})
	for j, code := range codes {
		m := x.pause(t, code)
		if len(m.PublicEvents) != 9 || len(m.Audit) != 32 {
			t.Fatal("private action became public or an action was lost")
		}
		for i, p := range m.Players {
			if p.AP != "3" || (i%4 == 1 && (p.Health != 2 || p.Range != 3)) {
				t.Fatalf("incorrect mixed action result for player %d", i)
			}
			clients[j][i].converge(t, m.view(p.ID, x.app.now()))
		}
		clients[j][32].converge(t, m.view("", x.app.now()))
	}
}

func TestConcurrentLethalShotsAndVictimOrder(t *testing.T) {
	x := newArena(t, 5, matchA)
	m := x.app.db.Matches[matchA]
	for _, p := range m.Players {
		p.AP = "2"
	}
	victim := m.Players[2]
	victim.Health = 1
	watch := observe(t, x, matchA, nil)
	dead := observe(t, x, matchA, x.cookies[2])
	var results [5]Result
	burst(t, 5, func(ctx context.Context, i int) error {
		o := Order{Code: matchA, ID: "shot", Kind: "shoot", TargetID: victim.ID}
		if i == 2 {
			o.Kind, o.TargetID = "upgrade", ""
		}
		return x.post(ctx, i, "action", o, 200, &results[i])
	})
	m = x.pause(t, matchA)
	hits := 0
	for i, r := range results {
		p := m.Players[i]
		if i == 2 {
			if p.Alive || p.AP != "0" || (p.Range == 3) != r.OK || (r.OK && !strings.Contains(m.Audit[0].Text, "upgraded")) {
				t.Fatal("victim acted after elimination")
			}
		} else if r.OK {
			hits++
			if p.AP != "1" || !strings.Contains(m.PublicEvents[0].Text, "Last blow: "+p.Name+".") {
				t.Fatal("incorrect lethal shot attribution or cost")
			}
		} else if p.AP != "2" {
			t.Fatal("losing shot spent AP")
		}
	}
	if hits != 1 || len(m.PublicEvents) != 2 || len(m.Ballot.Votes) != 1 {
		t.Fatal("expected one elimination and one new juror")
	}
	dead.converge(t, m.view(victim.ID, x.app.now()))
	watch.converge(t, m.view("", x.app.now()))
}

func TestConcurrentJuryClosure(t *testing.T) {
	x := newArena(t, 14, matchA)
	m := x.app.db.Matches[matchA]
	for _, p := range m.Players[2:] {
		m.eliminate(p, nil, x.app.now())
	}
	boundary := m.boundary(1)
	x.clock.Store(boundary.Add(-1).UnixNano())
	juror := observe(t, x, matchA, x.cookies[2])
	living := observe(t, x, matchA, x.cookies[0])
	vote := func(i int, day int64, id string) Order {
		return Order{Code: matchA, ID: id, Kind: "vote", BallotDay: day, TargetID: m.Players[i%2].ID}
	}
	burst(t, 12, func(ctx context.Context, i int) error {
		return x.order(ctx, i+2, vote(i, 0, "before"), true)
	})
	x.clock.Store(boundary.UnixNano())
	burst(t, 36, func(ctx context.Context, n int) error {
		i := n % 12
		switch n / 12 {
		case 0:
			return x.order(ctx, i+2, vote(i+1, 0, "too-late"), false)
		case 1:
			return x.order(ctx, i+2, vote(i+1, 1, "new"), true)
		default:
			return x.order(ctx, i+2, vote(i, 0, "before"), true)
		}
	})
	final := x.pause(t, matchA)
	for i, p := range final.Players {
		if i < 2 {
			if p.AP != "3" || len(p.Events) != 2 || p.Events[0].Text != "Jury award: +2 AP" {
				t.Fatal("wrong bonus or duplicate daily income")
			}
		} else if final.Ballot.Votes[p.ID] != vote(i+1, 1, "new").TargetID {
			t.Fatal("stale or replayed vote crossed ballot boundary")
		}
	}
	juror.converge(t, final.view(m.Players[2].ID, boundary))
	living.converge(t, final.view(m.HostID, boundary))
}

func TestConcurrentLobbyTurnover(t *testing.T) {
	x := newArena(t, 32, matchA)
	m := x.app.db.Matches[matchA]
	m.Status, m.Size, m.Ballot, m.StartedAt = "lobby", 0, nil, time.Time{}
	for _, c := range x.cookies[16:] {
		delete(x.app.db.Users[x.app.db.Sessions[digest(c.Value)].User].Matches, matchA)
	}
	m.Players = m.Players[:16]
	watch := observe(t, x, matchA, nil)
	newHost := observe(t, x, matchA, x.cookies[8])
	burst(t, 24, func(ctx context.Context, i int) error {
		if i < 8 {
			return x.manage(ctx, i, matchA, "leave")
		}
		return x.post(ctx, i+8, "join", map[string]string{"code": matchA, "name": "Guest" + strconv.Itoa(i)}, 201, nil)
	})
	if err := x.manage(t.Context(), 8, matchA, "start"); err != nil {
		t.Fatal(err)
	}
	final := x.app.db.Matches[matchA]
	if final.HostID != m.Players[8].ID || len(final.Players) != 24 {
		t.Fatal("wrong final host or roster")
	}
	if err := validateDatabase(x.app.db); err != nil {
		t.Fatal(err)
	}
	watch.converge(t, final.view("", x.app.now()))
	newHost.converge(t, final.view(final.HostID, x.app.now()))
}

func TestConcurrentStartAndJoin(t *testing.T) {
	x := newArena(t, 32, matchA)
	m := x.app.db.Matches[matchA]
	m.Status, m.Size, m.Ballot, m.StartedAt = "lobby", 0, nil, time.Time{}
	for _, c := range x.cookies[2:] {
		delete(x.app.db.Users[x.app.db.Sessions[digest(c.Value)].User].Matches, matchA)
	}
	m.Players = m.Players[:2]
	watch := observe(t, x, matchA, nil)
	var starts [2]Result
	var joined [32]Identity
	// Either host tab may win. Every concurrent join must be fully included
	// in that start or rejected; never add a player after positions are set.
	burst(t, 32, func(ctx context.Context, i int) error {
		if i < 2 {
			body := map[string]any{"code": matchA, "kind": "start", "boardSize": 12 + i, "rollover": fmt.Sprintf("%02d:00", 10+i)}
			return x.post(ctx, 0, "manage", body, 200, &starts[i])
		}
		return x.post(ctx, i, "join", map[string]string{"code": matchA, "name": fmt.Sprintf("Joiner%d", i)}, 0, &joined[i])
	})
	if starts[0].OK == starts[1].OK {
		t.Fatal("expected exactly one start")
	}
	winner := 0
	if starts[1].OK {
		winner = 1
	}
	final := x.app.db.Matches[matchA]
	if final.Status != "active" || final.Size != 12+winner || final.Rollover != fmt.Sprintf("%02d:00", 10+winner) {
		t.Fatal("competing starts mixed or replaced settings")
	}
	for i, c := range x.cookies {
		if i >= 2 && x.app.db.Users[x.app.db.Sessions[digest(c.Value)].User].Matches[matchA] != joined[i].PlayerID {
			t.Fatalf("player %d: response did not match final membership", i)
		}
	}
	if err := validateDatabase(x.app.db); err != nil {
		t.Fatal(err)
	}
	watch.converge(t, final.view("", x.app.now()))
}

func TestConcurrentContestedCell(t *testing.T) {
	x := newArena(t, 4, matchA)
	m := x.app.db.Matches[matchA]
	for i, pos := range [][2]int{{1, 0}, {0, 1}, {2, 1}, {1, 2}} {
		p := m.Players[i]
		p.X, p.Y, p.AP = pos[0], pos[1], "1"
	}
	watch := observe(t, x, matchA, nil)
	var results [32]Result
	burst(t, len(results), func(ctx context.Context, i int) error {
		o := Order{Code: matchA, ID: "same-order", Kind: "move", X: 1, Y: 1}
		return x.post(ctx, i%4, "action", o, 200, &results[i])
	})
	final := x.pause(t, matchA)
	winners := 0
	for i, p := range final.Players {
		for j := i + 4; j < len(results); j += 4 {
			if results[i] != results[j] {
				t.Fatal("retries disagreed on the original result")
			}
		}
		if results[i].OK {
			winners++
			if p.X != 1 || p.Y != 1 || p.AP != "0" || len(p.Events) != 1 {
				t.Fatal("winner must move and spend exactly once")
			}
		} else if p.AP != "1" || len(p.Events) != 0 {
			t.Fatal("failed claimant spent AP or received an event")
		}
	}
	if winners != 1 || len(final.Receipts) != 4 || len(final.PublicEvents) != 2 {
		t.Fatal("cell was not claimed exactly once")
	}
	watch.converge(t, final.view("", x.app.now()))
}

func TestConcurrentFailedCommit(t *testing.T) {
	x := newArena(t, 14, matchA)
	for _, p := range x.app.db.Matches[matchA].Players {
		p.AP = "2"
	}
	if err := x.order(t.Context(), 0, Order{Code: matchA, ID: "good", Kind: "move", X: 0, Y: 1}, true); err != nil {
		t.Fatal(err)
	}
	watch := observe(t, x, matchA, nil)
	owner := observe(t, x, matchA, x.cookies[0])
	store := x.app.store.(*memoryStore)
	store.fail = true
	burst(t, 14, func(ctx context.Context, i int) error {
		return x.post(ctx, i, "action", Order{Code: matchA, ID: "failed", Kind: "resign"}, 503, nil)
	})
	for _, r := range []*replica{watch, owner} {
		if r.stream.read(t, "unavailable") != "503" {
			t.Fatal("subscriber did not fail closed")
		}
	}
	x.waitStreams(t, 0)
	restored, err := newApp(store, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, db := range []Database{x.app.db, restored.db} {
		m := db.Matches[matchA]
		if len(m.PublicEvents) != 1 || len(m.Receipts) != 1 || m.Players[0].AP != "1" || len(m.Ballot.Votes) != 0 {
			t.Fatal("failed concurrent write escaped into memory or persistence")
		}
	}
}

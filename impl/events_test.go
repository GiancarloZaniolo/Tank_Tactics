package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type eventReader struct {
	*bufio.Reader
	body io.ReadCloser
}

func subscribe(t *testing.T, server *httptest.Server, code string, cookie *http.Cookie) eventReader {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	s, err := openStream(ctx, server, code, cookie)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.body.Close() })
	return s
}

// Return errors rather than calling Fatal from concurrent client goroutines.
func openStream(ctx context.Context, server *httptest.Server, code string, cookie *http.Cookie) (eventReader, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", server.URL+"/api/events?code="+code, nil)
	if err != nil {
		return eventReader{}, err
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	r, err := server.Client().Do(req)
	if err != nil {
		return eventReader{}, err
	}
	if r.StatusCode != 200 || r.Header.Get("Content-Type") != "text/event-stream" || r.Header.Get("X-Accel-Buffering") != "no" {
		r.Body.Close()
		return eventReader{}, fmt.Errorf("invalid stream response: %s", r.Status)
	}
	return eventReader{bufio.NewReader(r.Body), r.Body}, nil
}

func (s eventReader) read(t *testing.T, kind string) string {
	t.Helper()
	data, err := s.frame(kind)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (s eventReader) frame(kind string) (string, error) {
	line, err := s.ReadString('\n')
	if err != nil || line != "event: "+kind+"\n" {
		return "", fmt.Errorf("expected %s, got %q (%v)", kind, line, err)
	}
	data, err := s.ReadString('\n')
	if err != nil || !strings.HasPrefix(data, "data: ") {
		return "", fmt.Errorf("invalid event data: %v", err)
	}
	if end, err := s.ReadString('\n'); err != nil || end != "\n" {
		return "", fmt.Errorf("missing SSE delimiter")
	}
	return strings.TrimSpace(strings.TrimPrefix(data, "data: ")), nil
}

func TestStreamPrivacyReconnectAndLogout(t *testing.T) {
	a, _ := testApp(t)
	code, alice, bob, aid, bid := provision(t, a)
	m := a.db.Matches[code]
	m.player(aid).X, m.player(aid).Y, m.player(aid).AP = 0, 0, "6"
	m.player(bid).X, m.player(bid).Y = 1, 0
	srv := httptest.NewServer(a.handler())
	t.Cleanup(srv.Close)
	owner := subscribe(t, srv, code, alice)
	target := subscribe(t, srv, code, bob)
	watch := subscribe(t, srv, code, nil)
	initial := owner.read(t, "snapshot")
	target.read(t, "snapshot")
	if strings.Contains(watch.read(t, "snapshot"), `"you"`) {
		t.Fatal("spectator received private data")
	}
	act := func(o Order) {
		t.Helper()
		o.Code = code
		w := request(t, a, "POST", "/api/action", o, alice)
		if !strings.Contains(w.Body.String(), `"ok":true`) {
			t.Fatal(w.Body.String())
		}
	}
	act(Order{ID: "1", Kind: "upgrade"})
	upgrade := owner.read(t, "update")
	if !strings.Contains(upgrade, `"range":4`) || strings.Contains(upgrade, `"players"`) || strings.Contains(upgrade, "publicEvents") {
		t.Fatal("upgrade did not send only the owner's delta")
	}
	act(Order{ID: "2", Kind: "shoot", TargetID: bid})
	owner.read(t, "update")
	shot := target.read(t, "update")
	if !strings.Contains(shot, `"health":2`) || strings.Contains(shot, aid) || strings.Contains(shot, "Alice") {
		t.Fatal("target saw attacker or received a hidden upgrade event")
	}
	act(Order{ID: "3", Kind: "move", X: 0, Y: 1})
	move := watch.read(t, "update")
	if !strings.Contains(move, "changedPlayers") || !strings.Contains(move, "appendPublic") || strings.Contains(move, "health") || strings.Contains(move, "appendPrivate") {
		t.Fatal("spectator's first patch must contain only public movement")
	}
	owner.read(t, "update")
	owner.body.Close()
	act(Order{ID: "4", Kind: "transfer", TargetID: bid})
	reconnected := subscribe(t, srv, code, alice)
	var snapshot View
	if json.Unmarshal([]byte(reconnected.read(t, "snapshot")), &snapshot) != nil || snapshot.You.AP != "1" || len(snapshot.PrivateEvents) != 4 {
		t.Fatal("reconnect missed a committed action")
	}
	request(t, a, "POST", "/api/auth/logout", map[string]string{}, alice)
	if data := reconnected.read(t, "snapshot"); strings.Contains(data, `"you"`) || !strings.Contains(data, `"privateEvents":[]`) {
		t.Fatal("revoked stream retained private access")
	}
	request(t, a, "POST", "/api/action", Order{Code: code, ID: "exit", Kind: "resign"}, bob)
	if !strings.Contains(watch.read(t, "update"), `"status":"finished"`) {
		t.Fatal("missing terminal transition")
	}
	if _, err := watch.ReadByte(); err != io.EOF {
		t.Fatal("terminal stream not closed")
	}
	t.Logf("JSON payloads: snapshot %d B, upgrade %d B, public movement %d B", len(initial), len(upgrade), len(move))
}

func TestStreamStorageFailureAndMissingMatch(t *testing.T) {
	a, store := testApp(t)
	code, alice, _, _, _ := provision(t, a)
	srv := httptest.NewServer(a.handler())
	t.Cleanup(srv.Close)
	if subscribe(t, srv, "NOTFOUND", nil).read(t, "unavailable") != "404" {
		t.Fatal("missing match must not retry")
	}
	s := subscribe(t, srv, code, alice)
	s.read(t, "snapshot")
	store.fail = true
	request(t, a, "POST", "/api/manage", map[string]string{"kind": "pause", "code": code}, alice)
	if s.read(t, "unavailable") != "503" {
		t.Fatal("failed commit leaked to subscriber")
	}
}

func TestStreamExpiryAndDisconnect(t *testing.T) {
	a, _ := testApp(t)
	code, alice, _, _, _ := provision(t, a)
	closed := make(chan struct{})
	handler := a.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(closed)
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	s := subscribe(t, srv, code, alice)
	s.read(t, "snapshot")
	a.mu.Lock()
	expires := a.db.Sessions[digest(alice.Value)].Expires
	a.now = func() time.Time { return expires }
	for ch := range a.streams {
		wake(ch)
	}
	a.mu.Unlock()
	if data := s.read(t, "snapshot"); strings.Contains(data, `"you"`) || strings.Contains(data, "income:") {
		t.Fatal("expired session received private income")
	}
	s.body.Close()
	select {
	case <-closed:
		a.mu.Lock()
		defer a.mu.Unlock()
		if len(a.streams) != 0 {
			t.Fatal("subscriber leaked after disconnect")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("disconnect did not release the handler")
	}
}

func TestCoalescedUpdatesAndJuryPrivacy(t *testing.T) {
	m := engineMatch(engineTank("A", 0, 0, "0"), engineTank("B", 1, 0, "0"), engineTank("C", 2, 0, "0"))
	m.eliminate(m.player("C"), nil, engineTestEpoch)
	living, juror := m.view("A", engineTestEpoch), m.view("C", engineTestEpoch)
	m.Ballot.Votes["C"] = "B"
	if kind, _ := viewEvent(&living, m.view("A", engineTestEpoch.Add(time.Minute))); kind != "" {
		t.Fatal("jury vote or clock drift leaked an update")
	}
	if kind, _ := viewEvent(&juror, m.view("C", engineTestEpoch)); kind != "update" {
		t.Fatal("missing ballot change")
	}
	ch := make(chan struct{}, 1)
	for i := 0; i < 100; i++ {
		emit(&m.PublicEvents, "movement", engineTestEpoch)
		wake(ch)
	}
	<-ch
	_, patch := viewEvent(&living, m.view("A", engineTestEpoch))
	if len(patch.(map[string]any)["appendPublic"].([]Event)) != 100 {
		t.Fatal("coalescing lost history")
	}
}

func TestSchedulerWakesWithoutRequests(t *testing.T) {
	a, _ := testApp(t)
	code, _, _, _, _ := provision(t, a)
	m := a.db.Matches[code]
	start := time.Now()
	base := m.boundary(1).Add(-100 * time.Millisecond)
	a.now = func() time.Time { return base.Add(time.Since(start)) }
	ch := make(chan struct{}, 1)
	a.streams[ch] = code
	go a.schedule(t.Context())
	select {
	case <-ch:
		a.mu.Lock()
		defer a.mu.Unlock()
		if got := a.db.Matches[code]; got.Day != 1 || got.Players[0].AP != "1" {
			t.Fatal("scheduler missed first income")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no scheduled rollover")
	}
}

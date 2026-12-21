package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tanktactics/internal/securestore"
)

type memoryStore struct {
	data []byte
	fail bool
}

func (s *memoryStore) Load(context.Context) (Database, error) {
	if s.data == nil {
		return emptyDatabase(), nil
	}
	var d Database
	err := decodeStrict(s.data, &d)
	return d, err
}
func (s *memoryStore) Save(_ context.Context, _, next Database) error {
	if s.fail {
		return errors.New("disk full")
	}
	var err error
	s.data, err = json.Marshal(next)
	return err
}

func testApp(t *testing.T) (*App, *memoryStore) {
	t.Helper()
	s := &memoryStore{}
	a, err := newApp(s, false)
	if err != nil {
		t.Fatal(err)
	}
	a.now = func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	return a, s
}

func request(t *testing.T, a *App, method, path string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var b []byte
	if body != nil {
		var err error
		b, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Tank-Tactics", "1")
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	return w
}

// Game tests seed separate accounts without paying the password hashing cost.
func testUser(d *Database, now time.Time) *http.Cookie {
	key := randomID(8)
	d.Users[key] = &User{Username: key, Salt: randomID(16), Hash: make([]byte, 32), Codes: map[string]bool{}, Matches: map[string]string{}}
	return &http.Cookie{Name: "tt_session", Value: issueSession(d, key, now)}
}

func provision(t *testing.T, a *App) (string, *http.Cookie, *http.Cookie, string, string) {
	t.Helper()
	c1, c2 := testUser(&a.db, a.now()), testUser(&a.db, a.now())
	w := request(t, a, "POST", "/api/create", map[string]string{"name": "Alice", "matchName": "Test operation", "rollover": "00:00"}, c1)
	if w.Code != 201 {
		t.Fatalf("create: %s", w.Body.String())
	}
	var raw Identity
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	w = request(t, a, "POST", "/api/join", map[string]string{"name": "Bob", "code": raw.Code}, c2)
	if w.Code != 201 {
		t.Fatalf("join: %s", w.Body.String())
	}
	var other struct{ PlayerID string }
	_ = json.Unmarshal(w.Body.Bytes(), &other)
	w = request(t, a, "POST", "/api/manage", map[string]string{"code": raw.Code, "kind": "start"}, c1)
	if !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal(w.Body.String())
	}
	return raw.Code, c1, c2, raw.PlayerID, other.PlayerID
}

func TestHTTPPrivacyAndAuthorization(t *testing.T) {
	a, _ := testApp(t)
	code, alice, bob, aid, bid := provision(t, a)
	a.mu.Lock()
	m := a.db.Matches[code]
	p, q := m.player(aid), m.player(bid)
	p.X, p.Y, p.AP = 0, 0, "938475"
	q.X, q.Y, q.AP = 1, 0, "849302"
	a.mu.Unlock()
	w := request(t, a, "POST", "/api/action", Order{Code: code, ID: "hit", Kind: "shoot", TargetID: bid}, alice)
	if !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal(w.Body.String())
	}
	for _, viewer := range []*http.Cookie{nil, bob} {
		w = request(t, a, "GET", "/api/state?code="+code, nil, viewer)
		if strings.Contains(w.Body.String(), "938474") || strings.Contains(w.Body.String(), "Alice shot") || strings.Contains(w.Body.String(), `"audit"`) || strings.Contains(w.Body.String(), `"receipts"`) {
			t.Fatalf("private leak: %s", w.Body.String())
		}
		var v View
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		wantHealth := 0
		if viewer != nil {
			wantHealth = 1
		}
		if len(v.Players) != 2 || v.Players[1].ID != bid || strings.Count(w.Body.String(), `"health"`) != wantHealth {
			t.Fatal("health must appear only in the owner's private view")
		}
		if len(v.PublicEvents) != 3 {
			t.Fatalf("nonlethal shot added public event: %+v", v.PublicEvents)
		}
		if viewer == nil && (v.You != nil || len(v.PrivateEvents) > 0) {
			t.Fatal("spectator private view")
		}
		if viewer != nil && (v.You.Health != 2 || strings.Contains(w.Body.String(), "Shot Bob")) {
			t.Fatal("incorrect target view")
		}
	}
	w = request(t, a, "POST", "/api/manage", map[string]string{"code": code, "kind": "pause"}, bob)
	if w.Code != 403 {
		t.Fatal("nonhost management accepted")
	}
	w = request(t, a, "POST", "/api/action", Order{Code: code, ID: "anon", Kind: "resign"}, nil)
	if w.Code != 401 {
		t.Fatal("anonymous action accepted")
	}
	w = request(t, a, "POST", "/api/action", map[string]any{"code": code, "id": "impersonate", "kind": "resign", "playerId": bid}, alice)
	if w.Code != 400 {
		t.Fatal("actor override accepted")
	}
}

func TestHTTPConcurrentSpendAndRetriesAcrossRestart(t *testing.T) {
	a, s := testApp(t)
	code, cookie, _, aid, _ := provision(t, a)
	a.mu.Lock()
	p := a.db.Matches[code].player(aid)
	p.X, p.Y, p.AP = 0, 0, "1"
	a.db.Matches[code].Players[1].X, a.db.Matches[code].Players[1].Y = 4, 4
	a.mu.Unlock()
	orders := []Order{{Code: code, ID: "east", Kind: "move", X: 1, Y: 0}, {Code: code, ID: "south", Kind: "move", X: 0, Y: 1}}
	var wg sync.WaitGroup
	results := make([]Result, 2)
	for i, o := range orders {
		wg.Add(1)
		go func(i int, o Order) {
			defer wg.Done()
			w := request(t, a, "POST", "/api/action", o, cookie)
			if err := json.Unmarshal(w.Body.Bytes(), &results[i]); err != nil {
				t.Error(err)
			}
		}(i, o)
	}
	wg.Wait()
	if results[0].OK == results[1].OK {
		t.Fatalf("expected exactly one spend: %+v", results)
	}
	reloaded, err := newApp(s, false)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.now = a.now
	for i, o := range orders {
		w := request(t, reloaded, "POST", "/api/action", o, cookie)
		var got Result
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if got != results[i] {
			t.Fatal("receipt did not survive restart")
		}
	}
	if reloaded.db.Matches[code].player(aid).AP != "0" {
		t.Fatal("retry spent again")
	}
	orders[0].Kind = "resign"
	w := request(t, reloaded, "POST", "/api/action", orders[0], cookie)
	if strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal("conflicting retry accepted")
	}
}

func TestStorageFailureDoesNotPublishState(t *testing.T) {
	a, s := testApp(t)
	code, cookie, _, aid, _ := provision(t, a)
	before, _ := json.Marshal(a.db)
	s.fail = true
	w := request(t, a, "POST", "/api/action", Order{Code: code, ID: "failure", Kind: "resign"}, cookie)
	if w.Code != 503 {
		t.Fatal(w.Body.String())
	}
	after, _ := json.Marshal(a.db)
	if !bytes.Equal(before, after) {
		t.Fatal("failed commit published state")
	}
	if !a.db.Matches[code].player(aid).Alive || !a.unavailable {
		t.Fatal("fail-closed invariant")
	}
	w = request(t, a, "GET", "/api/state?code="+code, nil, cookie)
	if w.Code != 503 {
		t.Fatal("served ambiguous state")
	}
	s.fail = false
	reloaded, err := newApp(s, false)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.now = a.now
	w = request(t, reloaded, "POST", "/api/action", Order{Code: code, ID: "failure", Kind: "resign"}, cookie)
	if !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal("retry after recovery failed")
	}
}

func TestEncryptedRestartAndRecovery(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	wrapper, err := securestore.NewLocalKeyWrapper(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := openSQLite(dir, wrapper)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, err := newApp(s, false)
	if err != nil {
		t.Fatal(err)
	}
	w := request(t, a, "POST", "/api/auth/register", map[string]string{"username": "Commander", "password": randomID(16)}, nil)
	if w.Code != 201 {
		t.Fatal("registration failed")
	}
	var reply struct{ RecoveryCodes []string }
	_ = json.Unmarshal(w.Body.Bytes(), &reply)
	cookie := w.Result().Cookies()[0]
	w = request(t, a, "POST", "/api/create", map[string]string{"name": "SecretCommander", "matchName": "Encrypted operation"}, cookie)
	if w.Code != 201 || len(reply.RecoveryCodes) != 5 {
		t.Fatal("match or codes missing")
	}
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("weak cookie")
	}
	data, err := os.ReadFile(filepath.Join(dir, "state.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("SecretCommander")) || bytes.Contains(data, []byte(reply.RecoveryCodes[0])) {
		t.Fatal("plaintext persisted")
	}
	request(t, a, "POST", "/api/auth/logout", map[string]string{}, cookie)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openSQLite(dir, wrapper)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, err = newApp(s, false)
	if err != nil {
		t.Fatal(err)
	}
	reset := map[string]string{"username": "commander", "code": reply.RecoveryCodes[0], "newPassword": randomID(16)}
	w = request(t, a, "POST", "/api/auth/recover", reset, nil)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	w = request(t, a, "GET", "/api/matches", nil, w.Result().Cookies()[0])
	if !strings.Contains(w.Body.String(), "SecretCommander") || request(t, a, "POST", "/api/auth/recover", reset, nil).Code != 401 {
		t.Fatal("incorrect recovery")
	}
	if bytes.Contains(data, []byte(cookie.Value)) {
		t.Fatal("raw cookie in persistence")
	}
}

func TestCSRFAndStaticServing(t *testing.T) {
	a, _ := testApp(t)
	for _, origin := range []string{"https://evil.example", "null", "http://example.com"} {
		r := httptest.NewRequest("POST", "http://localhost/api/create", strings.NewReader(`{"name":"A","matchName":"M"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Tank-Tactics", "1")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatalf("accepted origin %s", origin)
		}
	}
	r := httptest.NewRequest("POST", "/api/create", strings.NewReader(`{}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("missing CSRF header accepted")
	}
	for _, path := range []string{"/", "/app.js", "/style.css"} {
		w := request(t, a, "GET", path, nil, nil)
		if w.Code != 200 {
			t.Fatalf("asset %s: %d", path, w.Code)
		}
		if w.Header().Get("Content-Security-Policy") == "" {
			t.Fatal("CSP missing")
		}
	}
	for _, path := range []string{"/game.go", "/data/master.key", "/internal/"} {
		w := request(t, a, "GET", path, nil, nil)
		if w.Code != 404 {
			t.Fatalf("unexpected file exposure %s", path)
		}
	}
}

func TestManagementClockLeaveAndTerminalPrivacy(t *testing.T) {
	a, _ := testApp(t)
	code, cookie, bob, aid, bid := provision(t, a)
	initial := a.now()
	now := initial.Add(22 * time.Hour)
	a.now = func() time.Time { return now }
	w := request(t, a, "POST", "/api/manage", map[string]string{"code": code, "kind": "pause"}, cookie)
	if !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal(w.Body.String())
	}
	now = now.Add(10 * time.Hour)
	w = request(t, a, "GET", "/api/state?code="+code, nil, cookie)
	var v View
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	if v.NextBoundary == nil || !v.NextBoundary.Equal(initial.Add(2*dayLength)) || v.Day != 1 || v.RemainingSeconds != 16*3600 || v.You.AP != "0" {
		t.Fatal("paused boundary moved the schedule or granted income")
	}
	request(t, a, "POST", "/api/manage", map[string]string{"code": code, "kind": "resume"}, cookie)
	if a.db.Matches[code].player(aid).AP != "0" {
		t.Fatal("resume paid skipped income")
	}
	now = now.Add(16 * time.Hour)
	request(t, a, "GET", "/api/state?code="+code, nil, cookie)
	if a.db.Matches[code].player(aid).AP != "1" {
		t.Fatal("boundary income missing")
	}
	w = request(t, a, "POST", "/api/action", Order{Code: code, ID: "resign", Kind: "resign"}, bob)
	if !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal(w.Body.String())
	}
	m := a.db.Matches[code]
	if m.Status != "finished" || m.WinnerID != aid || m.player(bid).Alive {
		t.Fatal("resignation result incorrect")
	}
	w = request(t, a, "POST", "/api/manage", map[string]string{"code": code, "kind": "resume"}, cookie)
	if strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal("terminal resumed")
	}
	w = request(t, a, "POST", "/api/action", Order{Code: code, ID: "resign", Kind: "resign"}, bob)
	if !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal("terminal retry not returned")
	}
	w = request(t, a, "GET", "/api/state?code="+code, nil, nil)
	if strings.Contains(w.Body.String(), `"ap"`) || strings.Contains(w.Body.String(), `"range"`) {
		t.Fatal("terminal secrets revealed")
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || len(v.Players) != 2 || !v.Players[0].Alive || v.Players[1].Alive || strings.Contains(w.Body.String(), `"health"`) {
		t.Fatalf("terminal public view incorrect: %+v (%v)", v.Players, err)
	}
}

func TestDebugSkipDay(t *testing.T) {
	a, store := testApp(t)
	code, host, guest, aid, _ := provision(t, a)
	now := a.now().Add(time.Hour)
	a.now = func() time.Time { return now }
	manage := func(cookie *http.Cookie, kind string, day int) *httptest.ResponseRecorder {
		return request(t, a, "POST", "/api/manage", map[string]any{"code": code, "kind": kind, "day": day}, cookie)
	}
	view := func(cookie *http.Cookie) string {
		return request(t, a, "GET", "/api/state?code="+code, nil, cookie).Body.String()
	}
	if strings.Contains(view(host), `"canSkipDay"`) || strings.Contains(manage(host, "skip-day", 0).Body.String(), `"ok":true`) {
		t.Fatal("debug enabled by default")
	}
	a.debugNextDay = true
	if !strings.Contains(view(host), `"canSkipDay":true`) || strings.Contains(view(guest), `"canSkipDay"`) || manage(guest, "skip-day", 0).Code != 403 {
		t.Fatal("debug control is not host-only")
	}
	manage(host, "pause", 0)
	if strings.Contains(view(host), `"canSkipDay"`) || strings.Contains(manage(host, "skip-day", 0).Body.String(), `"ok":true`) {
		t.Fatal("debug skip worked while paused")
	}
	manage(host, "resume", 0)
	next := a.db.Matches[code].boundary(1)
	if w := manage(host, "skip-day", 0); !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal(w.Body.String())
	}
	if strings.Contains(manage(host, "skip-day", 0).Body.String(), `"ok":true`) {
		t.Fatal("duplicate skip advanced another day")
	}
	reloaded, err := newApp(store, false)
	if err != nil {
		t.Fatal(err)
	}
	m := reloaded.db.Matches[code]
	if m.Day != 1 || m.Ballot.Day != 1 || m.player(aid).AP != "1" || !m.boundary(2).Equal(next) {
		t.Fatalf("skip did not persist exactly one boundary: %+v", m)
	}
	if events := m.player(aid).Events; len(events) == 0 || !events[len(events)-1].Time.Equal(now) {
		t.Fatal("debug income should be timestamped at the skip")
	}
	now = now.Add(17 * time.Minute)
	manage(host, "skip-day", 1)
	m = a.db.Matches[code]
	if m.Day != 2 || !m.boundary(3).Equal(next) || m.advance(next.Add(-time.Second)) {
		t.Fatal("repeated skip shifted the countdown")
	}
	if !m.advance(next) || m.Day != 3 || m.player(aid).AP != "3" || m.advance(next) {
		t.Fatal("scheduled payout did not run exactly once at the original time")
	}
}

func TestJuryPrivacyAndAwardsAcrossPauseAndRestart(t *testing.T) {
	a, store := testApp(t)
	code, host, bob, aid, bid := provision(t, a)
	start := a.now()
	now := start
	a.now = func() time.Time { return now }
	manage := func(kind string, want bool) {
		t.Helper()
		w := request(t, a, "POST", "/api/manage", map[string]string{"code": code, "kind": kind}, host)
		if w.Code != 200 || strings.Contains(w.Body.String(), `"ok":true`) != want {
			t.Fatalf("%s: %d %s", kind, w.Code, w.Body.String())
		}
	}
	order := func(cookie *http.Cookie, o Order, want bool) {
		t.Helper()
		o.Code = code
		w := request(t, a, "POST", "/api/action", o, cookie)
		if w.Code != 200 || strings.Contains(w.Body.String(), `"ok":true`) != want {
			t.Fatalf("%+v: %d %s", o, w.Code, w.Body.String())
		}
	}
	view := func(cookie *http.Cookie) View {
		t.Helper()
		w := request(t, a, "GET", "/api/state?code="+code, nil, cookie)
		var v View
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil {
			t.Fatal(w.Body.String())
		}
		return v
	}
	// Seed eliminated players with authenticated sessions and one more living tank.
	jurors := []*http.Cookie{}
	if err := a.update("", []string{code}, func(d *Database) error {
		m := d.Matches[code]
		m.player(aid).X, m.player(aid).Y = 0, 0
		m.player(bid).X, m.player(bid).Y = 1, 0
		m.Players = append(m.Players, engineTank("late", 2, 0, "1"))
		for _, id := range []string{"J1", "J2", "J3", "J4"} {
			m.Players = append(m.Players, &Tank{ID: id, Name: id, AP: "0", Range: 2})
			m.Ballot.Votes[id] = ""
		}
		for _, id := range []string{"J1", "J2", "J3", "J4", "late"} {
			cookie := testUser(d, now)
			d.Users[d.Sessions[digest(cookie.Value)].User].Matches[code] = id
			jurors = append(jurors, cookie)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if view(jurors[0]).Jury == nil {
		t.Fatal("missing immediate jury access")
	}
	now = start.Add(dayLength)
	manage("pause", true) // The active boundary wins the exact-time tie.
	if v := view(jurors[0]); v.Jury == nil || v.Jury.Day != 1 || len(v.Jury.Votes) != 4 || view(host).You.AP != "1" {
		t.Fatalf("pause at exact boundary did not settle first: %+v", v)
	}
	order(jurors[0], Order{ID: "paused", Kind: "vote", BallotDay: 1, TargetID: aid}, false)
	manage("resume", true)
	order(jurors[0], Order{ID: "before-resign", Kind: "vote", BallotDay: 1, TargetID: "late"}, true)
	order(jurors[4], Order{ID: "resign", Kind: "resign"}, true)
	if h := view(jurors[4]).JuryHistory; len(h) != 1 || len(h[0].Votes) != 4 {
		t.Fatal("new juror should see the earlier ballot with its original roster")
	}
	order(jurors[4], Order{ID: "immediate", Kind: "vote", BallotDay: 1, TargetID: bid}, true)
	order(jurors[0], Order{ID: "dead-target", Kind: "vote", BallotDay: 1, TargetID: "late"}, false)
	vote := Order{ID: "vote", Kind: "vote", BallotDay: 1, TargetID: aid}
	order(host, vote, false)
	order(jurors[0], vote, true)
	if v := view(jurors[1]); v.Jury.Votes[0].TargetID != bid || v.Jury.Votes[1].TargetID != aid || v.Jury.Votes[2].TargetID != "" {
		t.Fatal("eligible juror cannot see selections and abstentions")
	}
	for _, cookie := range []*http.Cookie{host, bob, nil} {
		if v := view(cookie); v.Jury != nil || v.JuryHistory != nil {
			t.Fatal("ballot leaked to an ineligible viewer")
		}
	}
	order(jurors[1], vote, true)
	order(jurors[2], vote, true)
	order(jurors[3], vote, true)
	order(jurors[3], Order{ID: "replace", Kind: "vote", BallotDay: 1, TargetID: bid}, true)
	order(jurors[3], Order{ID: "withdraw", Kind: "vote", BallotDay: 1}, true)
	now = start.Add(2*dayLength - time.Hour)
	manage("pause", true)
	var err error
	a, err = newApp(store, false)
	if err != nil {
		t.Fatal(err)
	}
	a.now = func() time.Time { return now }
	now = start.Add(3 * dayLength)
	manage("resume", true) // This exact boundary is skipped too.
	if v := view(jurors[0]); v.Day != 3 || v.Jury.Day != 1 || v.Jury.Votes[1].TargetID != aid || v.Jury.Votes[4].TargetID != "" || view(host).You.AP != "1" {
		t.Fatalf("pause or restart changed ballot or granted points: %+v", v)
	}
	// Voting still uses the ballot's opening day, not the current game day.
	order(jurors[3], Order{ID: "late-in-ballot", Kind: "vote", BallotDay: 1, TargetID: aid}, true)
	now = start.Add(4 * dayLength)
	order(jurors[0], Order{ID: "new-stale", Kind: "vote", BallotDay: 1, TargetID: bid}, false)
	order(jurors[0], vote, true) // Receipt, not a vote on the new ballot.
	if v := view(host); v.You.AP != "3" || !strings.Contains(v.PrivateEvents[len(v.PrivateEvents)-2].Text, "Jury award") {
		t.Fatalf("expected one jury award and one normal grant: %+v", v)
	}
	if v := view(bob); v.You.AP != "2" {
		t.Fatalf("nonrecipient gained unexpected AP: %+v", v)
	}
	if v := view(jurors[4]); v.Jury == nil || v.Jury.Day != 4 || len(v.Jury.Votes) != 5 || v.Jury.Votes[1].TargetID != "" {
		t.Fatalf("new ballot retained an old vote or missed a juror: %+v", v)
	}
	a, err = newApp(store, false)
	if err != nil {
		t.Fatal(err)
	}
	a.now = func() time.Time { return now }
	h := view(jurors[4]).JuryHistory
	if len(h) != 2 || h[1].Day != 1 || h[1].ClosedDay != 4 || h[1].Awards[aid] != 1 || h[1].Votes["J4"] != aid || h[1].Votes["late"] != bid {
		t.Fatalf("expected final votes and awards after restart, no extra paused ballots: %+v", h)
	}
	if view(host).JuryHistory != nil || view(nil).JuryHistory != nil {
		t.Fatal("closed ballot leaked to living host or spectator")
	}
	manage("cancel", true)
	if v := view(jurors[0]); v.Jury != nil || v.JuryHistory != nil || a.db.Matches[code].Ballot != nil || len(a.db.Matches[code].JuryHistory) != 2 {
		t.Fatal("cancelled ballot was not discarded")
	}
}

func TestLobbyLeaveTransfersHostAndKeepsAccount(t *testing.T) {
	a, _ := testApp(t)
	host := testUser(&a.db, a.now())
	w := request(t, a, "POST", "/api/create", map[string]string{"name": "First", "matchName": "Lobby"}, host)
	var first Identity
	_ = json.Unmarshal(w.Body.Bytes(), &first)
	w = request(t, a, "POST", "/api/join", map[string]string{"code": first.Code, "name": "Second"}, testUser(&a.db, a.now()))
	var second Identity
	_ = json.Unmarshal(w.Body.Bytes(), &second)
	w = request(t, a, "POST", "/api/manage", map[string]string{"code": first.Code, "kind": "leave"}, host)
	if !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal(w.Body.String())
	}
	if a.db.Matches[first.Code].HostID != second.PlayerID {
		t.Fatal("host not transferred")
	}
	w = request(t, a, "GET", "/api/matches", nil, host)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatal("leaving should only remove the membership")
	}
}

func TestInvalidDatabaseFailsStartup(t *testing.T) {
	for _, raw := range []string{`{}`, `{"version":999,"matches":{},"sessions":{},"recovery":{}}`, `{"version":1,"matches":{"BAD":null},"sessions":{},"recovery":{}}`} {
		if _, err := newApp(&memoryStore{data: []byte(raw)}, false); err == nil {
			t.Fatalf("accepted invalid database: %s", raw)
		}
	}
}

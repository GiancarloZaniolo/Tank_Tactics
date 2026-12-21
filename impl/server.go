package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

//go:embed web/*
var frontend embed.FS

type Identity struct {
	Code     string `json:"code"`
	PlayerID string `json:"playerId"`
}

type Session struct {
	Identity
	Expires time.Time `json:"expires"`
}

type Database struct {
	Version  int                 `json:"version"`
	Matches  map[string]*Match   `json:"matches"`
	Sessions map[string]Session  `json:"sessions"`
	Recovery map[string]Identity `json:"recovery"`
}

type SnapshotStore interface {
	Load(context.Context) ([]byte, error)
	Save(context.Context, []byte) error
}

type App struct {
	mu            sync.Mutex
	db            Database
	store         SnapshotStore
	now           func() time.Time
	secureCookies bool
	debugNextDay  bool
	// Fail closed on any persistence failure; restart reloads authoritative disk state.
	unavailable bool
}

const databaseVersion = 2

func newApp(store SnapshotStore, secure bool) (*App, error) {
	a := &App{store: store, now: time.Now, secureCookies: secure, db: Database{Version: databaseVersion, Matches: map[string]*Match{}, Sessions: map[string]Session{}, Recovery: map[string]Identity{}}}
	data, err := store.Load(context.Background())
	if errors.Is(err, os.ErrNotExist) {
		return a, nil
	}
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var loaded Database
	if err := dec.Decode(&loaded); err != nil {
		return nil, fmt.Errorf("decode game state: %w", err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("trailing game state data")
	}
	if loaded.Version == 1 {
		a.db = loaded
		if err := a.update(func(d *Database) error {
			if err := migrateDatabase(d, a.now()); err != nil {
				return err
			}
			return prepareDatabase(*d)
		}); err != nil {
			return nil, fmt.Errorf("migrate saved matches: %w", err)
		}
		return a, nil
	}
	if err := prepareDatabase(loaded); err != nil {
		return nil, err
	}
	a.db = loaded
	return a, nil
}

func migrateDatabase(d *Database, now time.Time) error {
	for _, m := range d.Matches {
		if m == nil {
			return errors.New("missing legacy match")
		}
		if m.Status == "active" || m.Status == "paused" {
			for _, event := range m.PublicEvents {
				if event.Text == legacyMatchStartedEvent || event.Text == matchStartedEvent {
					m.StartedAt = event.Time
					break
				}
			}
			if m.StartedAt.IsZero() {
				return errors.New("legacy match has no recorded start")
			}
			// Keep settled balances. The new rules apply only to future boundaries.
			m.Day = m.dayAt(now)
			m.Ballot = &Ballot{Day: m.Day, Votes: make(map[string]string)}
		}
		m.Elapsed, m.ActiveSince = 0, time.Time{}
	}
	d.Version = databaseVersion
	return nil
}

// Upgrade older snapshots without resetting running clocks or existing votes.
func prepareDatabase(d Database) error {
	if err := validateDatabase(d); err != nil {
		return err
	}
	for _, m := range d.Matches {
		if m.Status == "lobby" {
			m.Settings.defaults()
		}
		for _, p := range m.Players {
			p.Range = min(p.Range, maxRange)
			if !p.Alive && m.Ballot != nil {
				if _, exists := m.Ballot.Votes[p.ID]; !exists {
					m.Ballot.Votes[p.ID] = ""
				}
			}
		}
	}
	return nil
}

func validateDatabase(d Database) error {
	if d.Version != databaseVersion || d.Matches == nil || d.Sessions == nil || d.Recovery == nil {
		return errors.New("invalid database version or maps")
	}
	for code, m := range d.Matches {
		if m == nil || m.Code != code || m.Receipts == nil || len(m.Players) == 0 || len(m.Players) > 32 || m.player(m.HostID) == nil {
			return errors.New("invalid persisted match")
		}
		switch m.Status {
		case "lobby", "active", "paused", "finished", "cancelled":
		default:
			return errors.New("invalid match status")
		}
		if m.Day < 0 || m.DebugTimeOffset < 0 || m.Elapsed != 0 || !m.ActiveSince.IsZero() {
			return errors.New("invalid game clock")
		}
		if m.Status == "active" || m.Status == "paused" {
			if m.StartedAt.IsZero() || m.Ballot == nil || m.Ballot.Votes == nil || m.Ballot.Day < 0 || m.Ballot.Day > m.Day {
				return errors.New("invalid match schedule or ballot")
			}
		} else if m.Ballot != nil {
			return errors.New("unexpected jury ballot")
		}
		if m.Settings != (Settings{}) && (!m.Settings.valid() || (m.Size != 0 && (m.Size != m.BoardSize || len(m.Players) > m.Size*m.Size))) {
			return errors.New("invalid match settings")
		}
		if m.Status != "lobby" && m.Status != "cancelled" && (m.Size < 5 || m.Size > 30) {
			return errors.New("invalid board size")
		}
		seen := map[string]bool{}
		occupied := map[[2]int]bool{}
		for _, p := range m.Players {
			if p == nil || p.ID == "" || seen[p.ID] || !canPay(p, 0) || p.Health < 0 || p.Health > 3 {
				return errors.New("invalid tank")
			}
			seen[p.ID] = true
			if m.Size > 0 && (p.X < 0 || p.Y < 0 || p.X >= m.Size || p.Y >= m.Size || p.Range < 2 || p.Range > 2*(m.Size-1)) {
				return errors.New("invalid tank geometry")
			}
			if m.Size > 0 && p.Alive {
				key := [2]int{p.X, p.Y}
				if occupied[key] {
					return errors.New("overlapping living tanks")
				}
				occupied[key] = true
			}
		}
		if m.Ballot != nil {
			for juror, target := range m.Ballot.Votes {
				p := m.player(juror)
				if p == nil || p.Alive || (target != "" && m.player(target) == nil) {
					return errors.New("invalid jury selection")
				}
			}
		}
	}
	return nil
}

// update publishes a cloned state only after encrypted persistence succeeds.
// All callers hold mu. No plaintext snapshot or audit is exposed to HTTP.
func (a *App) update(fn func(*Database) error) error {
	if a.unavailable {
		return errors.New("storage unavailable")
	}
	data, err := json.Marshal(a.db)
	if err != nil {
		return err
	}
	var next Database
	if err = json.Unmarshal(data, &next); err != nil {
		return err
	}
	if err = fn(&next); err != nil {
		return err
	}
	data, err = json.Marshal(next)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err = a.store.Save(ctx, data); err != nil {
		a.unavailable = true
		return errors.New("encrypted storage write failed; restart required")
	}
	a.db = next
	return nil
}

func (a *App) tick() error {
	return a.tickAt(a.now())
}

func (a *App) tickAt(now time.Time) error {
	due := false
	for _, m := range a.db.Matches {
		if m.boundaryDue(now) {
			due = true
			break
		}
	}
	if !due {
		return nil
	}
	return a.update(func(d *Database) error {
		for _, m := range d.Matches {
			m.advance(now)
		}
		return nil
	})
}

func digest(token string) string { s := sha256.Sum256([]byte(token)); return hex.EncodeToString(s[:]) }

func (a *App) identity(r *http.Request) (Identity, bool) {
	c, err := r.Cookie("tt_session")
	if err != nil {
		return Identity{}, false
	}
	s, ok := a.db.Sessions[digest(c.Value)]
	if !ok || !a.now().Before(s.Expires) {
		return Identity{}, false
	}
	m := a.db.Matches[s.Code]
	if m == nil || m.player(s.PlayerID) == nil {
		return Identity{}, false
	}
	return s.Identity, true
}

func (a *App) setCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{Name: "tt_session", Value: token, Path: "/", HttpOnly: true, Secure: a.secureCookies, SameSite: http.SameSiteStrictMode, MaxAge: 30 * 24 * 60 * 60})
}

func (a *App) clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: "tt_session", Value: "", Path: "/", HttpOnly: true, Secure: a.secureCookies, SameSite: http.SameSiteStrictMode, MaxAge: -1})
}

func issueSession(d *Database, id Identity, now time.Time) string {
	for k, s := range d.Sessions {
		if !now.Before(s.Expires) {
			delete(d.Sessions, k)
		}
	}
	token := randomID(32)
	d.Sessions[digest(token)] = Session{Identity: id, Expires: now.Add(30 * 24 * time.Hour)}
	return token
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func apiError(w http.ResponseWriter, status int, text string) {
	writeJSON(w, status, map[string]string{"error": text})
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		apiError(w, 415, "JSON content type required.")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		apiError(w, 400, "Invalid request body.")
		return false
	}
	if d.Decode(new(any)) != io.EOF {
		apiError(w, 400, "Exactly one JSON object is required.")
		return false
	}
	return true
}

func cleanName(s string, max int) (string, bool) {
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) < 1 || utf8.RuneCountInString(s) > max {
		return "", false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", false
		}
	}
	return s, true
}

func cleanCode(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func (a *App) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/session", a.session)
	mux.HandleFunc("GET /api/state", a.state)
	mux.HandleFunc("POST /api/create", a.create)
	mux.HandleFunc("POST /api/join", a.join)
	mux.HandleFunc("POST /api/recover", a.recover)
	mux.HandleFunc("POST /api/logout", a.logout)
	mux.HandleFunc("POST /api/action", a.action)
	mux.HandleFunc("POST /api/manage", a.manage)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.unavailable {
			http.Error(w, "unavailable", 503)
			return
		}
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { apiError(w, 404, "Unknown endpoint or method.") })
	assets, _ := fs.Sub(frontend, "web")
	files := http.FileServer(http.FS(assets))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" && r.Method != "HEAD" {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path != "/" && r.URL.Path != "/app.js" && r.URL.Path != "/style.css" {
			http.NotFound(w, r)
			return
		}
		files.ServeHTTP(w, r)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Method == "POST" {
			// Mandatory custom header prevents cross-origin simple/form requests.
			if r.Header.Get("X-Tank-Tactics") != "1" {
				apiError(w, 403, "Same-origin game request required.")
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" {
				u, err := url.Parse(origin)
				scheme := "http"
				if r.TLS != nil || a.secureCookies {
					scheme = "https"
				}
				if err != nil || u.Host != r.Host || u.Scheme != scheme || u.User != nil || u.Path != "" {
					apiError(w, 403, "Cross-origin request rejected.")
					return
				}
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func (a *App) session(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id, ok := a.identity(r)
	if !ok {
		apiError(w, 401, "No active session. Join or recover your commander.")
		return
	}
	writeJSON(w, 200, id)
}

func (a *App) state(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if a.unavailable || a.tickAt(now) != nil {
		apiError(w, 503, "Storage unavailable; operator restart required.")
		return
	}
	code := cleanCode(r.URL.Query().Get("code"))
	m := a.db.Matches[code]
	if m == nil {
		apiError(w, 404, "Match not found.")
		return
	}
	playerID := ""
	if id, ok := a.identity(r); ok && id.Code == code {
		playerID = id.PlayerID
	}
	v := m.view(playerID, now)
	v.CanSkipDay = a.debugNextDay && playerID != "" && playerID == m.HostID && m.Status == "active"
	writeJSON(w, 200, v)
}

func (a *App) create(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Settings
		Name      string `json:"name"`
		MatchName string `json:"matchName"`
	}
	if !decode(w, r, &q) {
		return
	}
	q.Settings.defaults()
	if !q.Settings.valid() {
		apiError(w, 400, "Board side must be 5–30 and rollover must be HH:MM UTC.")
		return
	}
	name, ok := cleanName(q.Name, 32)
	matchName, valid := cleanName(q.MatchName, 64)
	if !ok || !valid {
		apiError(w, 400, "Player name must be 1–32 characters; match name 1–64.")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.identity(r); ok {
		apiError(w, 409, "Log out before joining a different match.")
		return
	}
	var id Identity
	var token, recovery string
	err := a.update(func(d *Database) error {
		code := strings.ToUpper(randomID(6))
		for d.Matches[code] != nil {
			code = strings.ToUpper(randomID(6))
		}
		id = Identity{Code: code, PlayerID: randomID(16)}
		m := &Match{Code: code, Name: matchName, HostID: id.PlayerID, Status: "lobby", Receipts: map[string]Receipt{}, Players: []*Tank{{ID: id.PlayerID, Name: name, Alive: true, AP: "0"}}}
		m.Settings = q.Settings
		emit(&m.PublicEvents, name+" created the lobby.", a.now())
		d.Matches[code] = m
		recovery = randomID(32)
		d.Recovery[digest(recovery)] = id
		token = issueSession(d, id, a.now())
		return nil
	})
	if err != nil {
		apiError(w, 503, "Unable to persist match.")
		return
	}
	a.setCookie(w, token)
	writeJSON(w, 201, map[string]any{"code": id.Code, "playerId": id.PlayerID, "host": true, "recoveryToken": recovery})
}

func (a *App) join(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Code string `json:"code"`
		Name string `json:"name"`
	}
	if !decode(w, r, &q) {
		return
	}
	name, ok := cleanName(q.Name, 32)
	if !ok {
		apiError(w, 400, "Player name must be 1–32 characters.")
		return
	}
	q.Code = cleanCode(q.Code)
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.identity(r); ok {
		apiError(w, 409, "Log out before joining a different match.")
		return
	}
	m := a.db.Matches[q.Code]
	if m == nil {
		apiError(w, 404, "Match not found.")
		return
	}
	if m.Status != "lobby" || len(m.Players) >= 32 {
		apiError(w, 409, "Lobby is closed or full.")
		return
	}
	for _, p := range m.Players {
		if strings.EqualFold(p.Name, name) {
			apiError(w, 409, "Name is already in use in this match.")
			return
		}
	}
	id := Identity{Code: q.Code, PlayerID: randomID(16)}
	recovery := randomID(32)
	token := ""
	err := a.update(func(d *Database) error {
		m := d.Matches[q.Code]
		m.Players = append(m.Players, &Tank{ID: id.PlayerID, Name: name, Alive: true, AP: "0"})
		emit(&m.PublicEvents, name+" joined the lobby.", a.now())
		d.Recovery[digest(recovery)] = id
		token = issueSession(d, id, a.now())
		return nil
	})
	if err != nil {
		apiError(w, 503, "Unable to persist join.")
		return
	}
	a.setCookie(w, token)
	writeJSON(w, 201, map[string]any{"code": id.Code, "playerId": id.PlayerID, "recoveryToken": recovery})
}

func (a *App) recover(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &q) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	id, ok := a.db.Recovery[digest(strings.TrimSpace(q.Token))]
	if !ok || a.db.Matches[id.Code] == nil || a.db.Matches[id.Code].player(id.PlayerID) == nil {
		apiError(w, 401, "Invalid recovery token.")
		return
	}
	token := ""
	err := a.update(func(d *Database) error { token = issueSession(d, id, a.now()); return nil })
	if err != nil {
		apiError(w, 503, "Unable to persist recovery.")
		return
	}
	a.setCookie(w, token)
	writeJSON(w, 200, id)
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, err := r.Cookie("tt_session"); err == nil {
		if err = a.update(func(d *Database) error { delete(d.Sessions, digest(c.Value)); return nil }); err != nil {
			apiError(w, 503, "Unable to persist logout.")
			return
		}
	}
	a.clearCookie(w)
	writeJSON(w, 200, Result{OK: true, Message: "Logged out; your tank remains in the match."})
}

func (a *App) action(w http.ResponseWriter, r *http.Request) {
	var q Order
	if !decode(w, r, &q) {
		return
	}
	q.Code = cleanCode(q.Code)
	if len(q.ID) < 1 || len(q.ID) > 128 {
		apiError(w, 400, "A request identifier of 1–128 bytes is required.")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	id, ok := a.identity(r)
	if !ok || id.Code != q.Code {
		apiError(w, 401, "Player session required for this match.")
		return
	}
	if a.unavailable {
		apiError(w, 503, "Storage unavailable; operator restart required.")
		return
	}
	m := a.db.Matches[q.Code]
	if rec, ok := m.Receipts[id.PlayerID+":"+q.ID]; ok {
		if rec.Order != q {
			writeJSON(w, 200, Result{Message: "Request identifier was already used with different contents."})
			return
		}
		writeJSON(w, 200, rec.Result)
		return
	}
	var result Result
	err := a.update(func(d *Database) error {
		now := a.now()
		for _, m := range d.Matches {
			m.advance(now)
		}
		result = d.Matches[q.Code].act(id.PlayerID, q, now)
		return nil
	})
	if err != nil {
		apiError(w, 503, "Unable to persist order. Retry this exact request after recovery.")
		return
	}
	writeJSON(w, 200, result)
}

func (a *App) manage(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Code      string  `json:"code"`
		Kind      string  `json:"kind"`
		Day       *int64  `json:"day"`
		BoardSize *int    `json:"boardSize"`
		Rollover  *string `json:"rollover"`
	}
	if !decode(w, r, &q) {
		return
	}
	q.Code = cleanCode(q.Code)
	a.mu.Lock()
	defer a.mu.Unlock()
	id, ok := a.identity(r)
	if !ok || id.Code != q.Code {
		apiError(w, 401, "Player session required.")
		return
	}
	m := a.db.Matches[q.Code]
	if q.Kind != "leave" && m.HostID != id.PlayerID {
		apiError(w, 403, "Only the match host can manage this match.")
		return
	}
	var result Result
	err := a.update(func(d *Database) error {
		m := d.Matches[q.Code]
		now := a.now()
		m.advance(now)
		result = Result{Message: "That management action is not available."}
		switch q.Kind {
		case "start":
			settings := m.Settings
			settings.defaults()
			if q.BoardSize != nil {
				settings.BoardSize = *q.BoardSize
			}
			if q.Rollover != nil {
				settings.Rollover = *q.Rollover
			}
			result = m.startWithSettings(now, settings)
		case "pause":
			if m.Status == "active" {
				m.Status = "paused"
				emit(&m.PublicEvents, "Match paused.", now)
				result = Result{OK: true, Message: "Paused."}
			}
		case "resume":
			if m.Status == "paused" {
				m.Status = "active"
				emit(&m.PublicEvents, "Match resumed.", now)
				result = Result{OK: true, Message: "Resumed."}
			}
		case "skip-day":
			if a.debugNextDay && m.Status == "active" {
				if q.Day == nil || *q.Day != m.Day {
					result = Result{Message: "The day changed. Check the match before skipping again."}
					break
				}
				m.DebugTimeOffset += m.boundary(m.Day + 1).Sub(now)
				m.advance(now)
				emit(&m.PublicEvents, "Host advanced to the next day (debug).", now)
				result = Result{OK: true, Message: "Advanced to the next day."}
			}
		case "cancel":
			if m.Status == "active" || m.Status == "paused" || m.Status == "lobby" {
				m.Ballot = nil
				m.Status = "cancelled"
				m.discardAP(now)
				emit(&m.PublicEvents, "Match cancelled without a winner.", now)
				result = Result{OK: true, Message: "Cancelled."}
			}
		case "leave":
			if m.Status != "lobby" {
				break
			}
			p := m.player(id.PlayerID)
			emit(&m.PublicEvents, p.Name+" left the lobby.", now)
			for i, p := range m.Players {
				if p.ID == id.PlayerID {
					m.Players = append(m.Players[:i], m.Players[i+1:]...)
					break
				}
			}
			if len(m.Players) == 0 {
				delete(d.Matches, q.Code)
			} else if m.HostID == id.PlayerID {
				m.HostID = m.Players[0].ID
				emit(&m.PublicEvents, m.Players[0].Name+" is now host.", now)
			}
			for k, s := range d.Sessions {
				if s.Identity == id {
					delete(d.Sessions, k)
				}
			}
			for k, s := range d.Recovery {
				if s == id {
					delete(d.Recovery, k)
				}
			}
			result = Result{OK: true, Message: "Left the lobby."}
		}
		return nil
	})
	if err != nil {
		apiError(w, 503, "Unable to persist management action.")
		return
	}
	if q.Kind == "leave" && result.OK {
		a.clearCookie(w)
	}
	writeJSON(w, 200, result)
}

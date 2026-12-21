package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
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
	User    string    `json:"user"`
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires"`
}

type Database struct {
	Version  int                `json:"version"`
	Matches  map[string]*Match  `json:"matches"`
	Sessions map[string]Session `json:"sessions"`
	Users    map[string]*User   `json:"users"`
}

type StateStore interface {
	Load(context.Context) (Database, error)
	Save(context.Context, Database, Database) error
}

type App struct {
	streams       map[chan struct{}]string
	reschedule    chan struct{}
	avatarDir     string
	imageSlots    chan struct{}
	authSlots     chan struct{}
	limits        map[string]attempts
	mu            sync.Mutex
	db            Database
	store         StateStore
	now           func() time.Time
	secureCookies bool
	debugNextDay  bool
	// Fail closed on any persistence failure; restart reloads authoritative disk state.
	unavailable bool
}

const databaseVersion = 3

func emptyDatabase() Database {
	return Database{Version: databaseVersion, Matches: map[string]*Match{}, Sessions: map[string]Session{}, Users: map[string]*User{}}
}

func newApp(store StateStore, secure bool) (*App, error) {
	a := &App{store: store, now: time.Now, secureCookies: secure, authSlots: make(chan struct{}, 2), imageSlots: make(chan struct{}, 1), limits: make(map[string]attempts),
		streams: make(map[chan struct{}]string), reschedule: make(chan struct{}, 1)}
	loaded, err := store.Load(context.Background())
	if err != nil {
		return nil, err
	}
	if err := prepareDatabase(loaded); err != nil {
		return nil, err
	}
	a.db = loaded
	return a, nil
}

func decodeStrict(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("trailing game state data")
	}
	return nil
}

func prepareDatabase(loaded Database) error {
	if err := validateDatabase(loaded); err != nil {
		return err
	}
	for _, m := range loaded.Matches {
		for _, p := range m.Players {
			if p.Appearance == (Appearance{}) {
				p.Appearance = defaultAppearance(m.Players)
			} else if !p.Appearance.valid() {
				return errors.New("invalid player appearance")
			}
		}
	}
	return nil
}

func validateDatabase(d Database) error {
	if d.Version != databaseVersion || d.Matches == nil || d.Sessions == nil || d.Users == nil {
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
		if m.Day < 0 || m.DebugTimeOffset < 0 {
			return errors.New("invalid game clock")
		}
		if m.Status == "active" || m.Status == "paused" {
			if m.StartedAt.IsZero() || m.Ballot == nil || m.Ballot.Votes == nil || m.Ballot.Day < 0 || m.Ballot.Day > m.Day {
				return errors.New("invalid match schedule or ballot")
			}
		} else if m.Ballot != nil {
			return errors.New("unexpected jury ballot")
		}
		if !m.Settings.valid() || (m.Size != 0 && (m.Size != m.BoardSize || len(m.Players) > m.Size*m.Size)) {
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
			if m.Size > 0 && (p.X < 0 || p.Y < 0 || p.X >= m.Size || p.Y >= m.Size || p.Range < 2 || p.Range > maxRange) {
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
		validVotes := func(ballot Ballot) bool {
			for juror, target := range ballot.Votes {
				p := m.player(juror)
				if p == nil || p.Alive || (target != "" && m.player(target) == nil) {
					return false
				}
			}
			return true
		}
		if m.Ballot != nil && !validVotes(*m.Ballot) {
			return errors.New("invalid jury selection")
		}
		var lastClose int64
		for _, b := range m.JuryHistory {
			if b.Day < lastClose || b.ClosedDay <= b.Day || b.ClosedDay > m.Day || len(b.Votes) == 0 || !validVotes(b.Ballot) || b.Awards == nil {
				return errors.New("invalid jury history")
			}
			for id, ap := range b.Awards {
				if _, eliminated := b.Votes[id]; eliminated || !seen[id] || ap < 1 {
					return errors.New("invalid historical jury award")
				}
			}
			lastClose = b.ClosedDay
		}
	}
	return validateAccounts(d)
}

// Callers hold mu. Only the named existing user and matches may be mutated;
// new records, deletions and value-type session changes are safe on the map copies.
func (a *App) update(user string, codes []string, fn func(*Database) error) error {
	if a.unavailable {
		return errors.New("storage unavailable")
	}
	next := Database{Version: a.db.Version, Users: maps.Clone(a.db.Users), Matches: maps.Clone(a.db.Matches), Sessions: maps.Clone(a.db.Sessions)}
	if u := next.Users[user]; u != nil {
		copy := *u
		copy.Codes = maps.Clone(u.Codes)
		copy.Matches = maps.Clone(u.Matches)
		copy.Hash = bytes.Clone(u.Hash)
		next.Users[user] = &copy
	}
	for _, code := range codes {
		data, err := json.Marshal(a.db.Matches[code])
		if err != nil {
			return err
		}
		var m Match
		if err := json.Unmarshal(data, &m); err != nil {
			return err
		}
		next.Matches[code] = &m
	}
	if err := fn(&next); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := a.store.Save(ctx, a.db, next); err != nil {
		a.unavailable = true
		a.notify(nil)
		return errors.New("encrypted storage write failed; restart required")
	}
	previous := a.db
	a.db = next
	a.notify(&previous)
	return nil
}

func (a *App) dueMatches(now time.Time, include string) []string {
	var codes []string
	for code, m := range a.db.Matches {
		if code == include || m.boundaryDue(now) {
			codes = append(codes, code)
		}
	}
	return codes
}

func (a *App) tickAt(now time.Time) error {
	codes := a.dueMatches(now, "")
	if len(codes) == 0 {
		return nil
	}
	return a.update("", codes, func(d *Database) error {
		for _, code := range codes {
			d.Matches[code].advance(now)
		}
		return nil
	})
}

func digest(token string) string { s := sha256.Sum256([]byte(token)); return hex.EncodeToString(s[:]) }

func (a *App) account(r *http.Request) (*User, bool) {
	c, err := r.Cookie("tt_session")
	if err != nil {
		return nil, false
	}
	s, ok := a.db.Sessions[digest(c.Value)]
	if !ok || !a.now().Before(s.Expires) {
		return nil, false
	}
	u := a.db.Users[s.User]
	return u, u != nil
}

func (a *App) identity(r *http.Request, code string) (Identity, bool) {
	u, ok := a.account(r)
	if !ok {
		return Identity{}, false
	}
	player, ok := u.Matches[code]
	return Identity{Code: code, PlayerID: player}, ok
}

func (a *App) setCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{Name: "tt_session", Value: token, Path: "/", HttpOnly: true, Secure: a.secureCookies, SameSite: http.SameSiteStrictMode, MaxAge: 30 * 24 * 60 * 60})
}

func (a *App) clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: "tt_session", Value: "", Path: "/", HttpOnly: true, Secure: a.secureCookies, SameSite: http.SameSiteStrictMode, MaxAge: -1})
}

func issueSession(d *Database, user string, now time.Time) string {
	for k, s := range d.Sessions {
		if !now.Before(s.Expires) {
			delete(d.Sessions, k)
		}
	}
	token := randomID(32)
	d.Sessions[digest(token)] = Session{User: user, ID: randomID(16), Created: now, Expires: now.Add(30 * 24 * time.Hour)}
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
	mux.HandleFunc("GET /api/auth/me", a.session)
	mux.HandleFunc("GET /api/matches", a.matches)
	mux.HandleFunc("GET /api/auth/sessions", a.sessions)
	for _, kind := range []string{"register", "login", "recover", "password", "codes"} {
		mux.HandleFunc("POST /api/auth/"+kind, a.authenticate(kind))
	}
	mux.HandleFunc("POST /api/auth/logout", a.logout)
	mux.HandleFunc("POST /api/auth/logout-all", a.logoutAll)
	mux.HandleFunc("POST /api/auth/revoke", a.revoke)
	mux.HandleFunc("GET /join/{code}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/?join="+url.QueryEscape(cleanCode(r.PathValue("code"))), http.StatusSeeOther)
	})
	mux.HandleFunc("GET /api/state", a.state)
	mux.HandleFunc("GET /api/events", a.events)
	mux.HandleFunc("GET /api/presets", presets)
	mux.HandleFunc("POST /api/appearance", a.appearance)
	mux.HandleFunc("POST /api/avatar", a.uploadAvatar)
	mux.HandleFunc("GET /api/avatar/{id}", a.avatar)
	mux.HandleFunc("POST /api/create", a.create)
	mux.HandleFunc("POST /api/join", a.join)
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
	if a.unavailable {
		apiError(w, 503, "Account state unavailable.")
		return
	}
	u, ok := a.account(r)
	if !ok {
		apiError(w, 401, "Sign in to continue.")
		return
	}
	writeJSON(w, 200, map[string]any{"username": u.Username, "codesRemaining": len(u.Codes)})
}

func (a *App) state(w http.ResponseWriter, r *http.Request) {
	v, status := a.currentView(r, cleanCode(r.URL.Query().Get("code")), nil)
	if status == 503 {
		apiError(w, 503, "Storage unavailable; operator restart required.")
		return
	}
	if status == 404 {
		apiError(w, 404, "Match not found.")
		return
	}
	writeJSON(w, 200, v)
}

// Register and snapshot under the same lock. Published databases are immutable,
// so encoding and network I/O can run after releasing the lock.
func (a *App) currentView(r *http.Request, code string, subscribe chan struct{}) (View, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if a.unavailable || a.tickAt(now) != nil {
		return View{}, 503
	}
	m := a.db.Matches[code]
	if m == nil {
		return View{}, 404
	}
	if subscribe != nil {
		a.streams[subscribe] = code
	}
	playerID := ""
	if id, ok := a.identity(r, code); ok {
		playerID = id.PlayerID
	}
	v := m.view(playerID, now)
	v.CanSkipDay = a.debugNextDay && playerID != "" && playerID == m.HostID && m.Status == "active"
	return v, 200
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
	u, ok := a.account(r)
	if !ok {
		apiError(w, 401, "Sign in to create a match.")
		return
	}
	var id Identity
	err := a.update(u.key(), nil, func(d *Database) error {
		code := strings.ToUpper(randomID(6))
		for d.Matches[code] != nil {
			code = strings.ToUpper(randomID(6))
		}
		id = Identity{Code: code, PlayerID: randomID(16)}
		m := &Match{Code: code, Name: matchName, HostID: id.PlayerID, Status: "lobby", Receipts: map[string]Receipt{}, Players: []*Tank{{ID: id.PlayerID, Name: name, Alive: true, AP: "0"}}}
		m.Settings = q.Settings
		m.Players[0].Appearance = defaultAppearance(nil)
		emit(&m.PublicEvents, name+" created the lobby.", a.now())
		d.Matches[code] = m
		d.Users[u.key()].Matches[code] = id.PlayerID
		return nil
	})
	if err != nil {
		apiError(w, 503, "Unable to persist match.")
		return
	}
	writeJSON(w, 201, id)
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
	u, ok := a.account(r)
	if !ok {
		apiError(w, 401, "Sign in to join a match.")
		return
	}
	if _, joined := u.Matches[q.Code]; joined {
		apiError(w, 409, "You already belong to this match. Open it from My games.")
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
	err := a.update(u.key(), []string{q.Code}, func(d *Database) error {
		m := d.Matches[q.Code]
		m.Players = append(m.Players, &Tank{ID: id.PlayerID, Name: name, Alive: true, AP: "0", Appearance: defaultAppearance(m.Players)})
		emit(&m.PublicEvents, name+" joined the lobby.", a.now())
		d.Users[u.key()].Matches[id.Code] = id.PlayerID
		return nil
	})
	if err != nil {
		apiError(w, 503, "Unable to persist join.")
		return
	}
	writeJSON(w, 201, id)
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, err := r.Cookie("tt_session"); err == nil {
		if err = a.update("", nil, func(d *Database) error { delete(d.Sessions, digest(c.Value)); return nil }); err != nil {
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
	id, ok := a.identity(r, q.Code)
	if !ok {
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
	now := a.now()
	codes := a.dueMatches(now, q.Code)
	err := a.update("", codes, func(d *Database) error {
		for _, code := range codes {
			d.Matches[code].advance(now)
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
	u, ok := a.account(r)
	if !ok || u.Matches[q.Code] == "" {
		apiError(w, 401, "Player session required.")
		return
	}
	id := Identity{Code: q.Code, PlayerID: u.Matches[q.Code]}
	m := a.db.Matches[q.Code]
	if q.Kind != "leave" && m.HostID != id.PlayerID {
		apiError(w, 403, "Only the match host can manage this match.")
		return
	}
	var result Result
	user := ""
	if q.Kind == "leave" {
		user = u.key()
	}
	err := a.update(user, []string{q.Code}, func(d *Database) error {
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
				// Offset the extra day exactly so the next automatic payout stays put.
				m.DebugTimeOffset += dayLength
				m.advanceDay(now)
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
			delete(d.Users[u.key()].Matches, q.Code)
			result = Result{OK: true, Message: "Left the lobby."}
		}
		return nil
	})
	if err != nil {
		apiError(w, 503, "Unable to persist management action.")
		return
	}
	if q.Kind == "leave" && result.OK {
		a.removeAvatar(m.player(id.PlayerID).Appearance.Avatar)
	}
	writeJSON(w, 200, result)
}

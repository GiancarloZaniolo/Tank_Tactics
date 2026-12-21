package main

import (
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Users are indexed by immutable, case-insensitive username. Only per-match
// player IDs appear on the board. Never serialize User into an HTTP response.
type User struct {
	Username string            `json:"username"`
	Salt     string            `json:"salt"`
	Hash     []byte            `json:"hash"`
	Codes    map[string]bool   `json:"codes"`
	Matches  map[string]string `json:"matches"`
}

func (u *User) key() string { return strings.ToLower(u.Username) }

var usernamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{3,32}$`)

func validateAccounts(d Database) error {
	claimed := make(map[Identity]bool)
	for key, u := range d.Users {
		if u == nil || u.key() != key || !usernamePattern.MatchString(u.Username) || len(u.Hash) != 32 || len(u.Salt) != 32 || u.Matches == nil || u.Codes == nil {
			return errors.New("invalid account")
		}
		for code, player := range u.Matches {
			id := Identity{code, player}
			if claimed[id] || d.Matches[code] == nil || d.Matches[code].player(player) == nil {
				return errors.New("invalid membership")
			}
			claimed[id] = true
		}
	}
	for code, m := range d.Matches {
		for _, p := range m.Players {
			if !claimed[Identity{code, p.ID}] {
				return errors.New("unowned player")
			}
		}
	}
	for _, s := range d.Sessions {
		if d.Users[s.User] == nil || s.ID == "" || !s.Expires.After(s.Created) {
			return errors.New("invalid session")
		}
	}
	return nil
}

func passwordHash(password, salt string) []byte {
	return argon2.IDKey([]byte(password), []byte(salt), 3, 64*1024, 1, 32)
}

func newCodes(u *User) []string {
	u.Codes = make(map[string]bool)
	codes := make([]string, 5)
	for i := range codes {
		codes[i] = randomID(16)
		u.Codes[digest(codes[i])] = true
	}
	return codes
}

type attempts struct {
	count int
	until time.Time
}

// Limit expensive requests by peer and account. Do not trust forwarded IPs.
func (a *App) allowAuth(peer, key string) bool {
	now := a.now()
	for k, v := range a.limits {
		if !now.Before(v.until) {
			delete(a.limits, k)
		}
	}
	ip, _, err := net.SplitHostPort(peer)
	if err != nil {
		ip = peer
	}
	for _, rule := range []struct {
		key string
		max int
	}{{"ip:" + ip, 60}, {"user:" + key, 10}} {
		v := a.limits[rule.key]
		if v.count >= rule.max || len(a.limits) >= 10000 {
			return false
		}
		if v.count == 0 {
			v.until = now.Add(5 * time.Minute)
		}
		v.count++
		a.limits[rule.key] = v
	}
	return true
}

func (a *App) authenticate(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var q struct{ Username, Password, NewPassword, Code string }
		if !decode(w, r, &q) {
			return
		}
		q.Username = strings.TrimSpace(q.Username)
		change := kind == "password" || kind == "recover"
		protected := kind == "password" || kind == "codes"
		if kind == "register" {
			q.NewPassword = q.Password
		}
		if change || kind == "register" {
			if n := utf8.RuneCountInString(q.NewPassword); n < 12 || n > 256 {
				apiError(w, 400, "Use a password of 12–256 characters.")
				return
			}
		}
		a.mu.Lock()
		if protected {
			current, ok := a.account(r)
			if !ok {
				a.mu.Unlock()
				apiError(w, 401, "Sign in to continue.")
				return
			}
			q.Username = current.Username
		}
		if !usernamePattern.MatchString(q.Username) {
			a.mu.Unlock()
			apiError(w, 400, "Use 3–32 letters, digits, underscores or hyphens for your username.")
			return
		}
		key := strings.ToLower(q.Username)
		allowed := a.allowAuth(r.RemoteAddr, key)
		// Published snapshots are immutable; recheck credentials at commit.
		before := a.db.Users[key]
		a.mu.Unlock()
		if !allowed {
			apiError(w, 429, "Too many attempts. Try again in five minutes.")
			return
		}
		select {
		case a.authSlots <- struct{}{}:
			defer func() { <-a.authSlots }()
		default:
			apiError(w, 429, "Sign-in busy. Try again shortly.")
			return
		}
		var salt string
		var hash []byte
		if kind == "register" || change {
			salt = randomID(16)
			hash = passwordHash(q.NewPassword, salt)
		}
		if kind != "register" && kind != "recover" {
			oldSalt := randomID(16)
			if before != nil {
				oldSalt = before.Salt
			}
			candidate := passwordHash(q.Password, oldSalt)
			if before == nil || subtle.ConstantTimeCompare(candidate, before.Hash) != 1 {
				apiError(w, 401, "Incorrect username or password.")
				return
			}
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		u := a.db.Users[key]
		codeHash := digest(strings.TrimSpace(q.Code))
		if kind == "register" {
			if u != nil {
				apiError(w, 409, "Username unavailable.")
				return
			}
		} else if u == nil || before == nil || before.Salt != u.Salt || (kind == "recover" && !u.Codes[codeHash]) {
			apiError(w, 401, "Invalid or expired credentials.")
			return
		}
		if current, _ := a.account(r); protected && current != u {
			apiError(w, 401, "Sign in again.")
			return
		}
		var token string
		var codes []string
		err := a.update(key, nil, func(d *Database) error {
			if kind == "register" {
				d.Users[key] = &User{Username: q.Username, Salt: salt, Hash: hash, Matches: make(map[string]string)}
			}
			u := d.Users[key]
			if kind == "register" || kind == "codes" {
				codes = newCodes(u)
			}
			if change {
				u.Salt, u.Hash = salt, hash
				if kind == "recover" {
					delete(u.Codes, codeHash)
				}
				removeSessions(d, key, "")
			}
			if kind != "codes" {
				if c, err := r.Cookie("tt_session"); err == nil {
					delete(d.Sessions, digest(c.Value))
				}
				token = issueSession(d, key, a.now())
			}
			return nil
		})
		if err != nil {
			apiError(w, 503, "Could not save account.")
			return
		}
		delete(a.limits, "user:"+key)
		if token != "" {
			a.setCookie(w, token)
		}
		status := 200
		if kind == "register" {
			status = 201
		}
		writeJSON(w, status, map[string]any{"username": a.db.Users[key].Username, "recoveryCodes": codes})
	}
}

func removeSessions(d *Database, user, id string) {
	for k, s := range d.Sessions {
		if s.User == user && (id == "" || s.ID == id) {
			delete(d.Sessions, k)
		}
	}
}

func (a *App) sessions(w http.ResponseWriter, r *http.Request) {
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
	c, _ := r.Cookie("tt_session")
	list := []map[string]any{}
	for k, s := range a.db.Sessions {
		if s.User == u.key() && a.now().Before(s.Expires) {
			list = append(list, map[string]any{"id": s.ID, "created": s.Created, "expires": s.Expires, "current": k == digest(c.Value)})
		}
	}
	writeJSON(w, 200, list)
}

func (a *App) logoutAll(w http.ResponseWriter, r *http.Request) {
	a.endSessions(w, r, "")
}

func (a *App) revoke(w http.ResponseWriter, r *http.Request) {
	var q struct{ ID string }
	if !decode(w, r, &q) {
		return
	}
	if q.ID == "" {
		apiError(w, 400, "Choose a session.")
		return
	}
	a.endSessions(w, r, q.ID)
}

func (a *App) endSessions(w http.ResponseWriter, r *http.Request, id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	u, ok := a.account(r)
	if !ok {
		apiError(w, 401, "Sign in to continue.")
		return
	}
	if err := a.update("", nil, func(d *Database) error { removeSessions(d, u.key(), id); return nil }); err != nil {
		apiError(w, 503, "Could not update sessions.")
		return
	}
	if _, ok := a.account(r); !ok {
		a.clearCookie(w)
	}
	writeJSON(w, 200, Result{OK: true})
}

func (a *App) matches(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	u, ok := a.account(r)
	if !ok {
		apiError(w, 401, "Sign in to continue.")
		return
	}
	if a.unavailable || a.tickAt(a.now()) != nil {
		apiError(w, 503, "Match state unavailable.")
		return
	}
	list := []map[string]any{}
	for code, id := range u.Matches {
		m := a.db.Matches[code]
		p := m.player(id)
		alive := 0
		for _, tank := range m.Players {
			if tank.Alive {
				alive++
			}
		}
		item := map[string]any{"code": code, "name": m.Name, "status": m.Status, "day": m.Day, "player": p.Name, "host": id == m.HostID, "alive": alive, "total": len(m.Players)}
		if m.Ballot != nil {
			item["nextBoundary"] = m.boundary(m.Day + 1)
			if p.Alive {
				item["ap"] = p.AP
			} else {
				item["voted"] = m.Ballot.Votes[id] != ""
			}
		}
		list = append(list, item)
	}
	sort.Slice(list, func(i, j int) bool { return list[i]["code"].(string) < list[j]["code"].(string) })
	writeJSON(w, 200, list)
}

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAccountLifecycle(t *testing.T) {
	a, store := testApp(t)
	post := func(kind string, body map[string]string, session *http.Cookie, status int) *http.Response {
		t.Helper()
		w := request(t, a, "POST", "/api/auth/"+kind, body, session)
		if w.Code != status {
			t.Fatalf("%s returned %d, expected %d", kind, w.Code, status)
		}
		return w.Result()
	}
	credentials := map[string]string{"username": "PlayerOne", "password": randomID(16)}
	registered := post("register", credentials, nil, 201)
	first := registered.Cookies()[0]
	var original, replacement struct{ RecoveryCodes []string }
	if json.NewDecoder(registered.Body).Decode(&original) != nil || len(original.RecoveryCodes) != 5 {
		t.Fatal("missing recovery codes")
	}
	for _, secret := range []string{credentials["password"], original.RecoveryCodes[0], first.Value} {
		if bytes.Contains(store.data, []byte(secret)) {
			t.Fatal("raw credentials in snapshot")
		}
	}
	credentials["username"] = "playerone"
	post("register", credentials, nil, 409)
	second := post("login", credentials, nil, 200).Cookies()[0]
	var sessions []struct {
		ID      string
		Current bool
	}
	w := request(t, a, "GET", "/api/auth/sessions", nil, first)
	if json.Unmarshal(w.Body.Bytes(), &sessions) != nil || len(sessions) != 2 {
		t.Fatal("missing active sessions")
	}
	for _, s := range sessions {
		if !s.Current {
			post("revoke", map[string]string{"id": s.ID}, first, 200)
		}
	}
	check := func(cookie *http.Cookie, want int) {
		t.Helper()
		if request(t, a, "GET", "/api/auth/me", nil, cookie).Code != want {
			t.Fatal("unexpected account session state")
		}
	}
	check(first, 200)
	check(second, 401)
	newSet := post("codes", credentials, first, 200)
	if json.NewDecoder(newSet.Body).Decode(&replacement) != nil || len(replacement.RecoveryCodes) != 5 {
		t.Fatal("missing replacement codes")
	}
	reset := map[string]string{"username": "playerone", "newPassword": randomID(16), "code": original.RecoveryCodes[0]}
	post("recover", reset, nil, 401)
	reset["code"] = replacement.RecoveryCodes[0]
	third := post("recover", reset, nil, 200).Cookies()[0]
	check(first, 401)
	check(third, 200)
	changed := post("password", map[string]string{"password": reset["newPassword"], "newPassword": credentials["password"]}, third, 200).Cookies()[0]
	check(third, 401)
	check(changed, 200)
	post("logout-all", nil, changed, 200)
	check(changed, 401)
	last := post("login", credentials, nil, 200).Cookies()[0]
	expires := a.now().Add(30 * 24 * time.Hour)
	a.now = func() time.Time { return expires }
	check(last, 401)
}

func TestMultipleGamesAndInvites(t *testing.T) {
	a, _ := testApp(t)
	code, host, guest, _, _ := provision(t, a)
	create := map[string]string{"name": "Another alias", "matchName": "Private lobby"}
	if request(t, a, "POST", "/api/create", create, nil).Code != 401 {
		t.Fatal("creation requires an account")
	}
	w := request(t, a, "POST", "/api/create", create, host)
	var id Identity
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &id) != nil {
		t.Fatal("second match failed")
	}
	invite := request(t, a, "GET", "/join/"+id.Code, nil, nil)
	if invite.Code != 303 || invite.Header().Get("Location") != "/?join="+id.Code {
		t.Fatal("invite lost match code")
	}
	join := map[string]string{"name": "New name", "code": id.Code}
	if request(t, a, "POST", "/api/join", join, nil).Code != 401 || request(t, a, "POST", "/api/join", join, host).Code != 409 {
		t.Fatal("expected authenticated, unique membership")
	}
	for _, tc := range []struct {
		cookie *http.Cookie
		count  int
	}{{host, 2}, {guest, 1}} {
		var list []Identity
		w := request(t, a, "GET", "/api/matches", nil, tc.cookie)
		if json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list) != tc.count || !strings.Contains(w.Body.String(), code) {
			t.Fatal("unexpected dashboard memberships")
		}
	}
	w = request(t, a, "GET", "/api/state?code="+id.Code, nil, guest)
	if strings.Contains(w.Body.String(), `"you"`) || strings.Contains(w.Body.String(), a.db.Sessions[digest(host.Value)].User) {
		t.Fatal("nonmember received private state")
	}
	if request(t, a, "POST", "/api/join", join, guest).Code != 201 {
		t.Fatal("member of another game could not join")
	}
}

func TestAuthLimitsAndFailedPersistence(t *testing.T) {
	a, store := testApp(t)
	for i := 0; i < 10; i++ {
		if !a.allowAuth("localhost:123", "test") {
			t.Fatal("unexpected throttling")
		}
	}
	credentials := map[string]string{"username": "Test", "password": randomID(16)}
	if request(t, a, "POST", "/api/auth/login", credentials, nil).Code != 429 {
		t.Fatal("missing rate limit")
	}
	later := a.now().Add(5 * time.Minute)
	a.now = func() time.Time { return later }
	store.fail = true
	w := request(t, a, "POST", "/api/auth/register", credentials, nil)
	if w.Code != 503 || len(w.Result().Cookies()) != 0 || len(a.db.Users) != 0 || len(a.db.Sessions) != 0 {
		t.Fatal("failed registration published state")
	}
}

package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestDistinctDefaults(t *testing.T) {
	var players []*Tank
	seen := map[string]bool{}
	for i := 0; i < 32; i++ {
		s := defaultAppearance(players)
		if !s.valid() || seen[s.Icon] {
			t.Fatalf("invalid default for player %d: %+v", i, s)
		}
		seen[s.Icon] = true
		players = append(players, &Tank{Appearance: s})
	}
}

func TestLobbyAppearance(t *testing.T) {
	a, store := testApp(t)
	dir := filepath.Join(t.TempDir(), "avatars")
	if err := a.initAvatars(dir); err != nil {
		t.Fatal(err)
	}
	host := testUser(&a.db, a.now())
	guest := testUser(&a.db, a.now())
	outsider := testUser(&a.db, a.now())
	w := request(t, a, "POST", "/api/create", map[string]string{"name": "Host", "matchName": "Icons"}, host)
	var id Identity
	if json.Unmarshal(w.Body.Bytes(), &id) != nil || id.Code == "" {
		t.Fatal("missing lobby")
	}
	join := func() {
		t.Helper()
		if request(t, a, "POST", "/api/join", map[string]string{"name": "Guest", "code": id.Code}, guest).Code != 201 {
			t.Fatal("guest could not join")
		}
	}
	join()
	edit := func(icon, color string, who *http.Cookie, want int) {
		t.Helper()
		w := request(t, a, "POST", "/api/appearance", map[string]string{"code": id.Code, "icon": icon, "color": color}, who)
		if w.Code != want {
			t.Fatalf("appearance status %d, want %d", w.Code, want)
		}
	}
	edit(icons[4], colors[1], outsider, 403)
	edit("not a preset", colors[1], guest, 400)
	edit(icons[4], "not a color", guest, 400)
	edit(icons[4], colors[1], guest, 200)
	players := a.db.Matches[id.Code].view("", a.now()).Players
	if players[0].Appearance.Icon != icons[0] || players[1].Appearance.Icon != icons[4] {
		t.Fatal("public roster did not reflect only guest's change")
	}
	upload := func(data []byte, cookie *http.Cookie, want int) string {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/avatar?code="+id.Code+"&color=%23123456", bytes.NewReader(data))
		r.AddCookie(cookie)
		r.Header.Set("X-Tank-Tactics", "1")
		r.Header.Set("Content-Type", "image/png")
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("upload returned %d, expected %d", w.Code, want)
		}
		var s Appearance
		if want == 200 && (json.Unmarshal(w.Body.Bytes(), &s) != nil || !s.valid() || s.Avatar == "") {
			t.Fatal("invalid upload result")
		}
		return s.Avatar
	}
	img := image.NewNRGBA(image.Rect(0, 0, 3, 1))
	img.Set(1, 0, color.NRGBA{R: 255, A: 128})
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		t.Fatal(err)
	}
	data.WriteString("discard this metadata")
	upload(data.Bytes(), outsider, 403)
	upload([]byte("<svg/>"), guest, 400)
	upload(make([]byte, 5<<20+1), guest, 413)
	var oversized bytes.Buffer
	if err := png.Encode(&oversized, image.NewGray(image.Rect(0, 0, 4097, 1))); err != nil {
		t.Fatal(err)
	}
	upload(oversized.Bytes(), guest, 400)
	avatar := upload(data.Bytes(), guest, 200)
	url := "/api/avatar/" + avatar + "?code="
	if request(t, a, "GET", url+"OTHER", nil, nil).Code != 404 {
		t.Fatal("wrong match served avatar")
	}
	w = request(t, a, "GET", url+id.Code, nil, nil)
	if w.Code != 200 || bytes.Contains(w.Body.Bytes(), []byte("discard this metadata")) {
		t.Fatal("missing or unprocessed avatar")
	}
	decoded, err := png.Decode(w.Body)
	if err != nil || decoded.Bounds().Size() != image.Pt(128, 128) || color.NRGBAModel.Convert(decoded.At(0, 0)).(color.NRGBA).A != 128 {
		t.Fatal("expected transparent center crop")
	}
	path := filepath.Join(dir, avatar+".png")
	edit("", colors[2], guest, 200)
	if _, err := os.Stat(path); err != nil {
		t.Fatal("color change discarded the avatar")
	}
	edit(icons[3], colors[3], guest, 200)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("superseded file not removed")
	}
	avatar = upload(data.Bytes(), guest, 200)
	request(t, a, "POST", "/api/manage", map[string]string{"code": id.Code, "kind": "leave"}, guest)
	if _, err := os.Stat(filepath.Join(dir, avatar+".png")); !os.IsNotExist(err) {
		t.Fatal("leaving orphaned an avatar")
	}
	join()
	avatar = upload(data.Bytes(), guest, 200)
	store.fail = true
	upload(data.Bytes(), guest, 503)
	store.fail = false
	clock := a.now
	a, err = newApp(store, false)
	if err != nil {
		t.Fatal(err)
	}
	a.now = clock
	if err := a.initAvatars(dir); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || files[0].Name() != avatar+".png" {
		t.Fatal("restart did not retain exactly the committed avatar")
	}
	request(t, a, "POST", "/api/manage", map[string]string{"code": id.Code, "kind": "start"}, host)
	edit(icons[2], colors[3], host, 409)
	upload(data.Bytes(), guest, 409)
}

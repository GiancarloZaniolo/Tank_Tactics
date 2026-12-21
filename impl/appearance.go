package main

import (
	"bytes"
	"errors"
	"image"
	_ "image/jpeg"
	"image/png"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

type Appearance struct {
	Icon   string `json:"icon"`
	Color  string `json:"color"`
	Avatar string `json:"avatar,omitempty"`
}

var icons = []string{"🦅", "🐺", "🐉", "👑", "⚓", "🦁", "🌙", "🔥", "🦊", "🐻", "🦈", "🐍", "🦉", "🐙", "🦋", "🐢", "🏰", "🚀", "⚡", "🌲", "🍄", "💎", "🌵", "🌋", "☀️", "🌊", "🪐", "🛡️", "🗻", "🧭", "🌹", "⭐"}
var colors = []string{"#51dfc3", "#ff9566", "#c799ff", "#ffd166", "#71baff", "#fd829e", "#a0d65a", "#edeef0"}
var colorPattern = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
var avatarPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

func presets(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string][]string{"icons": icons, "colors": colors})
}

func (s Appearance) valid() bool {
	if !colorPattern.MatchString(s.Color) {
		return false
	}
	if s.Avatar != "" {
		return s.Icon == "" && avatarPattern.MatchString(s.Avatar)
	}
	for _, icon := range icons {
		if icon == s.Icon {
			return true
		}
	}
	return false
}

func defaultAppearance(players []*Tank) Appearance {
	used := make(map[string]bool)
	for _, p := range players {
		used[p.Appearance.Icon] = true
	}
	for i, icon := range icons {
		if !used[icon] {
			return Appearance{Icon: icon, Color: colors[i%len(colors)]}
		}
	}
	return Appearance{Icon: icons[0], Color: colors[0]}
}

// Files have server-generated IDs, never client filenames. Collect interrupted
// uploads only after the authoritative snapshot has loaded successfully.
func (a *App) initAvatars(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("avatar directory must be private")
	}
	a.avatarDir = dir
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	used := make(map[string]bool)
	for _, m := range a.db.Matches {
		for _, p := range m.Players {
			used[p.Appearance.Avatar] = true
		}
	}
	for _, entry := range entries {
		id, pngFile := strings.CutSuffix(entry.Name(), ".png")
		if pngFile && entry.Type().IsRegular() && !used[id] {
			a.removeAvatar(id)
		}
	}
	return nil
}

func (a *App) removeAvatar(id string) {
	if a.avatarDir != "" && avatarPattern.MatchString(id) {
		if err := os.Remove(filepath.Join(a.avatarDir, id+".png")); err != nil && !os.IsNotExist(err) {
			log.Print("Avatar cleanup deferred until restart")
		}
	}
}

func (a *App) avatar(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !avatarPattern.MatchString(id) || a.avatarDir == "" {
		http.NotFound(w, r)
		return
	}
	a.mu.Lock()
	m := a.db.Matches[cleanCode(r.URL.Query().Get("code"))]
	allowed := false
	if !a.unavailable && m != nil {
		for _, p := range m.Players {
			if p.Appearance.Avatar == id {
				allowed = true
				break
			}
		}
	}
	a.mu.Unlock()
	if !allowed {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
	http.ServeFile(w, r, filepath.Join(a.avatarDir, id+".png"))
}

// Called with the server lock. Only the account's own lobby membership is editable.
func (a *App) editor(w http.ResponseWriter, r *http.Request, code string) *Tank {
	id, ok := a.identity(r, code)
	if !ok {
		apiError(w, 403, "Join this lobby to edit your appearance.")
		return nil
	}
	m := a.db.Matches[code]
	if m.Status != "lobby" {
		apiError(w, 409, "Appearance is locked outside the lobby.")
		return nil
	}
	return m.player(id.PlayerID)
}

func (a *App) saveAppearance(w http.ResponseWriter, code string, p *Tank, next Appearance) {
	if err := a.update("", []string{code}, func(d *Database) error {
		d.Matches[code].player(p.ID).Appearance = next
		return nil
	}); err != nil {
		// A failed snapshot sync may still have committed. Keep both files until restart.
		apiError(w, 503, "Could not save appearance.")
		return
	}
	if p.Appearance.Avatar != next.Avatar {
		a.removeAvatar(p.Appearance.Avatar)
	}
	writeJSON(w, 200, next)
}

func (a *App) appearance(w http.ResponseWriter, r *http.Request) {
	var q struct{ Code, Icon, Color string }
	if !decode(w, r, &q) {
		return
	}
	code := cleanCode(q.Code)
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.editor(w, r, code)
	if p == nil {
		return
	}
	next := Appearance{Icon: q.Icon, Color: q.Color}
	if q.Icon == "" {
		next.Avatar = p.Appearance.Avatar // Color-only edit of this player's picture.
	}
	if !next.valid() {
		apiError(w, 400, "Choose a preset icon and a valid color.")
		return
	}
	a.saveAppearance(w, code, p, next)
}

func avatarPNG(data []byte) ([]byte, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "png" && format != "jpeg" && format != "webp") || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 4096 || cfg.Height > 4096 {
		return nil, errors.New("use a PNG, JPEG or WebP up to 4096 × 4096")
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil || src.Bounds().Size() != image.Pt(cfg.Width, cfg.Height) {
		return nil, errors.New("invalid image")
	}
	side := min(cfg.Width, cfg.Height)
	origin := src.Bounds().Min.Add(image.Pt((cfg.Width-side)/2, (cfg.Height-side)/2))
	dst := image.NewNRGBA(image.Rect(0, 0, 128, 128))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, image.Rectangle{Min: origin, Max: origin.Add(image.Pt(side, side))}, draw.Src, nil)
	var out bytes.Buffer
	err = png.Encode(&out, dst)
	return out.Bytes(), err
}

func (a *App) uploadAvatar(w http.ResponseWriter, r *http.Request) {
	code := cleanCode(r.URL.Query().Get("code"))
	color := r.URL.Query().Get("color")
	if !colorPattern.MatchString(color) {
		apiError(w, 400, "Invalid color.")
		return
	}
	a.mu.Lock()
	p := a.editor(w, r, code)
	a.mu.Unlock()
	if p == nil {
		return
	}
	select {
	case a.imageSlots <- struct{}{}:
		defer func() { <-a.imageSlots }()
	default:
		apiError(w, 429, "Another image is processing. Try again shortly.")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 5<<20))
	if err != nil {
		apiError(w, 413, "Use an image up to 5 MiB.")
		return
	}
	processed, err := avatarPNG(data)
	if err != nil {
		apiError(w, 400, "Use a valid PNG, JPEG or WebP up to 4096 × 4096.")
		return
	}
	// Check again after the expensive decode: the host may already have started.
	a.mu.Lock()
	defer a.mu.Unlock()
	current := a.editor(w, r, code)
	if current == nil {
		return
	}
	if current.ID != p.ID || a.avatarDir == "" || a.unavailable {
		apiError(w, 503, "Avatar storage unavailable.")
		return
	}
	id := randomID(16)
	f, err := os.OpenFile(filepath.Join(a.avatarDir, id+".png"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		apiError(w, 503, "Cannot create avatar.")
		return
	}
	_, err = f.Write(processed)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		a.removeAvatar(id)
		apiError(w, 503, "Cannot store avatar.")
		return
	}
	// Persist the directory entry before the encrypted snapshot can reference it.
	dir, err := os.Open(a.avatarDir)
	if err == nil {
		err = dir.Sync()
		dir.Close()
	}
	if err != nil {
		a.removeAvatar(id)
		apiError(w, 503, "Cannot store avatar.")
		return
	}
	a.saveAppearance(w, code, current, Appearance{Avatar: id, Color: color})
}

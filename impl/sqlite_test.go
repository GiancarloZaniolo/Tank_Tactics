package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"tanktactics/internal/securestore"
)

func sqliteFixture(t *testing.T) (string, securestore.KeyWrapper) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	wrapper, err := securestore.NewLocalKeyWrapper(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	return dir, wrapper
}

func TestSQLiteImportAndIncrementalWrites(t *testing.T) {
	dir, wrapper := sqliteFixture(t)
	old, mem := testApp(t)
	code, cookie, _, _, _ := provision(t, old)
	other, _, _, _, _ := provision(t, old)
	legacy := filepath.Join(dir, "state.enc.json")
	if err := securestore.New(legacy, wrapper).Save(t.Context(), mem.data); err != nil {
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
	a.now = old.now
	if !reflect.DeepEqual(a.db, old.db) {
		t.Fatal("migration changed game data")
	}
	if data, err := securestore.New(legacy+".migrated", wrapper).Load(t.Context()); err != nil || !bytes.Equal(data, mem.data) {
		t.Fatal("original encrypted backup unavailable", err)
	}
	row := func(code string) []byte {
		t.Helper()
		var data []byte
		if err := s.QueryRow("SELECT payload FROM matches WHERE id=?", s.id("matches", code)).Scan(&data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	before, untouched := row(code), row(other)
	w := request(t, a, "POST", "/api/manage", map[string]string{"code": code, "kind": "pause"}, cookie)
	if !strings.Contains(w.Body.String(), `"ok":true`) || bytes.Equal(before, row(code)) || !bytes.Equal(untouched, row(other)) {
		t.Fatal("expected only the paused match to change", w.Body.String())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openSQLite(dir, wrapper)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	reloaded, err := newApp(s, false)
	if err != nil || !reflect.DeepEqual(reloaded.db, a.db) {
		t.Fatal("restart did not retain the latest SQLite state", err)
	}

	// Creation writes the host's membership before inserting the match.
	if _, err := s.Exec(`CREATE TRIGGER reject_match BEFORE INSERT ON matches BEGIN SELECT RAISE(ABORT, 'storage failure'); END`); err != nil {
		t.Fatal(err)
	}
	reloaded.now = old.now
	w = request(t, reloaded, "POST", "/api/create", map[string]string{"name": "Alice", "matchName": "Rollback"}, cookie)
	if w.Code != 503 || !reloaded.unavailable || !reflect.DeepEqual(reloaded.db, a.db) {
		t.Fatal("failed commit published changes", w.Body.String())
	}
	disk, err := s.Load(t.Context())
	if err != nil || !reflect.DeepEqual(disk, a.db) {
		t.Fatal("failed commit left partial changes on disk", err)
	}
}

func TestSQLiteRefusesCorruptState(t *testing.T) {
	dir, wrapper := sqliteFixture(t)
	legacy := filepath.Join(dir, "state.enc.json")
	if err := securestore.New(legacy, wrapper).Save(t.Context(), []byte(`{"version":3}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := openSQLite(dir, wrapper); err == nil {
		t.Fatal("accepted invalid legacy data")
	}
	if _, err := os.Stat(filepath.Join(dir, "state.sqlite3")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published database despite failed migration")
	}
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	s, err := openSQLite(dir, wrapper)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Exec("UPDATE metadata SET payload = zeroblob(32)"); err != nil {
		t.Fatal(err)
	}
	if _, err := newApp(s, false); err == nil {
		t.Fatal("accepted corrupt SQLite metadata")
	}
}

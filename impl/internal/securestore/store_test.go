package securestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func testDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func testWrapper(t *testing.T, path string) KeyWrapper {
	t.Helper()
	w, err := NewLocalKeyWrapper(path)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func readEnvelope(t *testing.T, path string) envelope {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var e envelope
	if err := json.Unmarshal(b, &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func writeEnvelope(t *testing.T, path string, e envelope) {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRoundTripAndFreshDataKeys(t *testing.T) {
	ctx := context.Background()
	dir := testDir(t)
	keyPath, path := filepath.Join(dir, "master"), filepath.Join(dir, "state")
	w := testWrapper(t, keyPath)
	s := New(path, w)
	if _, err := s.Load(ctx); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing snapshot: %v", err)
	}
	plaintext := []byte("private snapshot\x00\xff")
	if err := s.Save(ctx, plaintext); err != nil {
		t.Fatal(err)
	}
	first := readEnvelope(t, path)
	firstKey, err := w.Unwrap(ctx, first.KeyID, first.WrappedKey)
	if err != nil {
		t.Fatal(err)
	}
	defer erase(firstKey)
	if err := s.Save(ctx, plaintext); err != nil {
		t.Fatal(err)
	}
	second := readEnvelope(t, path)
	secondKey, err := w.Unwrap(ctx, second.KeyID, second.WrappedKey)
	if err != nil {
		t.Fatal(err)
	}
	defer erase(secondKey)
	if bytes.Equal(firstKey, secondKey) || bytes.Equal(first.Nonce, second.Nonce) || bytes.Equal(first.Ciphertext, second.Ciphertext) {
		t.Fatal("Save reused encryption material")
	}
	reopened := New(path, testWrapper(t, keyPath))
	got, err := reopened.Load(ctx)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("reopened roundtrip: %x, %v", got, err)
	}
	if err := reopened.Save(ctx, nil); err != nil {
		t.Fatal(err)
	}
	got, err = reopened.Load(ctx)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty roundtrip: %x, %v", got, err)
	}
}

func TestTamperAndMalformedEnvelopes(t *testing.T) {
	dir := testDir(t)
	w := testWrapper(t, filepath.Join(dir, "master"))
	path := filepath.Join(dir, "state")
	s := New(path, w)
	ctx := context.Background()
	cases := map[string]func(*envelope){
		"version":               func(e *envelope) { e.Version++ },
		"key id":                func(e *envelope) { e.KeyID += "tampered" },
		"empty key id":          func(e *envelope) { e.KeyID = "" },
		"long key id":           func(e *envelope) { e.KeyID = string(bytes.Repeat([]byte("x"), maxKeyIDSize+1)) },
		"wrapped key":           func(e *envelope) { e.WrappedKey[len(e.WrappedKey)-1] ^= 1 },
		"empty wrapped key":     func(e *envelope) { e.WrappedKey = nil },
		"oversized wrapped key": func(e *envelope) { e.WrappedKey = make([]byte, maxWrappedKeySize+1) },
		"short wrapped key":     func(e *envelope) { e.WrappedKey = []byte{1} },
		"nonce":                 func(e *envelope) { e.Nonce[0] ^= 1 },
		"short nonce":           func(e *envelope) { e.Nonce = e.Nonce[:1] },
		"ciphertext":            func(e *envelope) { e.Ciphertext[0] ^= 1 },
		"short ciphertext":      func(e *envelope) { e.Ciphertext = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			if err := s.Save(ctx, []byte("secret")); err != nil {
				t.Fatal(err)
			}
			e := readEnvelope(t, path)
			mutate(&e)
			writeEnvelope(t, path, e)
			if got, err := s.Load(ctx); err == nil || got != nil {
				t.Fatalf("accepted tampered snapshot: %x, %v", got, err)
			}
		})
	}
	for _, data := range []string{"", "{", "null", "{}", `{"version":1,"nonce":"not base64!"}`, `{} {}`, `{"extra":true}`} {
		t.Run("corrupt "+data, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			if got, err := s.Load(ctx); err == nil || got != nil {
				t.Fatalf("accepted corrupt JSON: %x, %v", got, err)
			}
		})
	}
}

type testProvider struct {
	wrap   func(context.Context, []byte) (string, []byte, error)
	unwrap func(context.Context, string, []byte) ([]byte, error)
}

func (p testProvider) Wrap(ctx context.Context, b []byte) (string, []byte, error) {
	return p.wrap(ctx, b)
}

func (p testProvider) Unwrap(ctx context.Context, id string, b []byte) ([]byte, error) {
	return p.unwrap(ctx, id, b)
}

func TestMetadataIsAuthenticated(t *testing.T) {
	ctx := context.Background()
	dir := testDir(t)
	w := testWrapper(t, filepath.Join(dir, "master"))
	path := filepath.Join(dir, "state")
	s := New(path, w)
	if err := s.Save(ctx, []byte("secret")); err != nil {
		t.Fatal(err)
	}
	e := readEnvelope(t, path)
	originalID := e.KeyID
	e.KeyID = "alias"
	writeEnvelope(t, path, e)
	// This provider deliberately accepts an alias. GCM must still reject the
	// modified metadata rather than relying solely on provider validation.
	s.wrapper = testProvider{unwrap: func(ctx context.Context, _ string, b []byte) ([]byte, error) {
		return w.Unwrap(ctx, originalID, b)
	}}
	if got, err := s.Load(ctx); err == nil || got != nil {
		t.Fatalf("key ID not authenticated: %x, %v", got, err)
	}
}

func TestProviderErrorsAndInvalidKeys(t *testing.T) {
	ctx := context.Background()
	dir := testDir(t)
	w := testWrapper(t, filepath.Join(dir, "master"))
	path := filepath.Join(dir, "state")
	s := New(path, w)
	if err := s.Save(ctx, []byte("old state")); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("provider unavailable")
	failing := testProvider{
		wrap:   func(context.Context, []byte) (string, []byte, error) { return "", nil, sentinel },
		unwrap: func(context.Context, string, []byte) ([]byte, error) { return nil, sentinel },
	}
	s.wrapper = failing
	if err := s.Save(ctx, []byte("new state")); !errors.Is(err, sentinel) {
		t.Fatalf("wrap error not preserved: %v", err)
	}
	if got, err := s.Load(ctx); !errors.Is(err, sentinel) || got != nil {
		t.Fatalf("unwrap error not preserved: %x, %v", got, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("failed Save changed state: %v", err)
	}
	for _, size := range []int{0, 16, 24, 31, 33} {
		s.wrapper = testProvider{unwrap: func(context.Context, string, []byte) ([]byte, error) {
			return make([]byte, size), nil
		}}
		if got, err := s.Load(ctx); err == nil || got != nil {
			t.Fatalf("accepted %d-byte data key", size)
		}
	}
	s.wrapper = nil
	if err := s.Save(ctx, nil); err == nil {
		t.Fatal("accepted nil wrapper for Save")
	}
	if _, err := s.Load(ctx); err == nil {
		t.Fatal("accepted nil wrapper for Load")
	}
}

func TestContextCancellationPreservesState(t *testing.T) {
	dir := testDir(t)
	w := testWrapper(t, filepath.Join(dir, "master"))
	path := filepath.Join(dir, "state")
	s := New(path, w)
	ctx := context.Background()
	if err := s.Save(ctx, []byte("old")); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Save(canceled, []byte("new")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Save: %v", err)
	}
	if _, err := s.Load(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Load: %v", err)
	}
	during, cancelDuring := context.WithCancel(ctx)
	defer cancelDuring()
	s.wrapper = testProvider{wrap: func(ctx context.Context, b []byte) (string, []byte, error) {
		id, wrapped, err := w.Wrap(ctx, b)
		cancelDuring()
		return id, wrapped, err
	}}
	if err := s.Save(during, []byte("new")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation during provider call: %v", err)
	}
	s.wrapper = w
	got, err := s.Load(ctx)
	if err != nil || string(got) != "old" {
		t.Fatalf("cancellation changed state: %q, %v", got, err)
	}
	loadCtx, cancelLoad := context.WithCancel(ctx)
	defer cancelLoad()
	s.wrapper = testProvider{unwrap: func(ctx context.Context, id string, b []byte) ([]byte, error) {
		key, err := w.Unwrap(ctx, id, b)
		cancelLoad()
		return key, err
	}}
	if got, err := s.Load(loadCtx); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("Load ignored provider cancellation: %x, %v", got, err)
	}
}

func TestPermissionsAndAtomicFailure(t *testing.T) {
	ctx := context.Background()
	dir := testDir(t)
	w := testWrapper(t, filepath.Join(dir, "keys", "master"))
	path := filepath.Join(dir, "snapshots", "state")
	s := New(path, w)
	if err := s.Save(ctx, []byte("secret")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{
		filepath.Join(dir, "keys"):           0700,
		filepath.Join(dir, "keys", "master"): 0600,
		filepath.Join(dir, "snapshots"):      0700,
		path:                                 0600,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Fatalf("%s: mode %o, want %o", path, info.Mode().Perm(), want)
		}
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, []byte("replacement")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("replacement permissions: %v, %v", info, err)
	}
	// Rename onto an existing directory fails after the temp file is synced.
	target := filepath.Join(dir, "snapshots", "blocked")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := New(target, w).Save(ctx, []byte("new")); err == nil {
		t.Fatal("expected rename failure")
	}
	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "state" && entry.Name() != "blocked" {
			t.Fatalf("temp file leaked: %s", entry.Name())
		}
	}
	got, err := s.Load(ctx)
	if err != nil || string(got) != "replacement" {
		t.Fatalf("failed write damaged neighboring state: %q, %v", got, err)
	}
	if err := os.Chmod(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, nil); err == nil {
		t.Fatal("accepted insecure directory")
	}
}

func TestInputSizeLimits(t *testing.T) {
	dir := testDir(t)
	w := testWrapper(t, filepath.Join(dir, "master"))
	path := filepath.Join(dir, "state")
	s := New(path, w)
	if err := s.Save(context.Background(), make([]byte, MaxPlaintextSize+1)); err == nil {
		t.Fatal("accepted oversized plaintext")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxEnvelopeSize + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(context.Background()); err == nil {
		t.Fatal("accepted oversized envelope")
	}
}

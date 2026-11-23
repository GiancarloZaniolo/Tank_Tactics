package securestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestLocalKeyPersistenceAndFingerprint(t *testing.T) {
	dir := testDir(t)
	path := filepath.Join(dir, "master")
	w := testWrapper(t, path)
	master, err := os.ReadFile(path)
	if err != nil || len(master) != keySize {
		t.Fatalf("master key size: %d, %v", len(master), err)
	}
	defer erase(master)
	hash := sha256.Sum256(master)
	ctx := context.Background()
	key := bytes.Repeat([]byte{42}, keySize)
	id, wrapped, err := w.Wrap(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if id != "local-aes256-gcm:"+hex.EncodeToString(hash[:]) {
		t.Fatalf("unexpected fingerprint: %s", id)
	}
	reopened := testWrapper(t, path)
	got, err := reopened.Unwrap(ctx, id, wrapped)
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("unwrap after reopen: %x, %v", got, err)
	}
	_, second, err := reopened.Wrap(ctx, key)
	if err != nil || bytes.Equal(second, wrapped) {
		t.Fatalf("wrapping nonce not fresh: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(master, after) {
		t.Fatalf("master was regenerated: %v", err)
	}
	other := testWrapper(t, filepath.Join(dir, "other"))
	if _, err := other.Unwrap(ctx, id, wrapped); err == nil {
		t.Fatal("wrong key accepted")
	}
	wrapped[len(wrapped)-1] ^= 1
	if _, err := reopened.Unwrap(ctx, id, wrapped); err == nil {
		t.Fatal("tampered wrapped key accepted")
	}
	if _, _, err := w.Wrap(ctx, []byte("short")); err == nil {
		t.Fatal("short data key accepted")
	}
	for _, n := range []int{0, 1, 12, 59, 61, 1024} {
		if _, err := w.Unwrap(ctx, id, make([]byte, n)); err == nil {
			t.Fatalf("accepted wrapped key length %d", n)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := w.Wrap(canceled, key); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wrap cancellation: %v", err)
	}
	if _, err := w.Unwrap(canceled, id, wrapped); !errors.Is(err, context.Canceled) {
		t.Fatalf("Unwrap cancellation: %v", err)
	}
}

func TestCorruptMasterNeverRegenerated(t *testing.T) {
	for _, size := range []int{0, 1, 31, 33, 4096} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			path := filepath.Join(testDir(t), "master")
			bad := bytes.Repeat([]byte{7}, size)
			if err := os.WriteFile(path, bad, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := NewLocalKeyWrapper(path); err == nil {
				t.Fatalf("accepted corrupt %d-byte key", size)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(bad, after) {
				t.Fatalf("corrupt key replaced: %v", err)
			}
		})
	}
}

func TestMasterKeyUnsafeFiles(t *testing.T) {
	dir := testDir(t)
	path := filepath.Join(dir, "master")
	testWrapper(t, path)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLocalKeyWrapper(path); err == nil {
		t.Fatal("accepted insecure key permissions")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLocalKeyWrapper(link); err == nil {
		t.Fatal("accepted symlink key")
	}
	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "missing"), dangling); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLocalKeyWrapper(dangling); err == nil {
		t.Fatal("accepted dangling symlink key")
	}
	if _, err := os.Stat(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created dangling link target: %v", err)
	}
	directory := filepath.Join(dir, "directory")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLocalKeyWrapper(directory); err == nil {
		t.Fatal("accepted directory key")
	}
}

func TestWrongMasterCannotLoadSnapshot(t *testing.T) {
	dir := testDir(t)
	path := filepath.Join(dir, "state")
	w := testWrapper(t, filepath.Join(dir, "master"))
	if err := New(path, w).Save(context.Background(), []byte("secret")); err != nil {
		t.Fatal(err)
	}
	wrong := testWrapper(t, filepath.Join(dir, "wrong"))
	if got, err := New(path, wrong).Load(context.Background()); err == nil || got != nil {
		t.Fatalf("wrong master decrypted snapshot: %x, %v", got, err)
	}
}

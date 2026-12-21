package securestore

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"
)

const (
	formatVersion = 1
	keySize       = 32
	nonceSize     = 12
	tagSize       = 16
	// MaxPlaintextSize bounds snapshot allocation and on-disk input processing.
	MaxPlaintextSize  = 64 << 20
	maxEnvelopeSize   = 96 << 20
	maxWrappedKeySize = 64 << 10
	maxKeyIDSize      = 1024
)

// KeyWrapper protects data keys. Implementations must support concurrent use,
// authenticate wrapped keys, and honor context cancellation where possible.
// Returned slices must be owned by the caller, which may erase plaintext keys.
type KeyWrapper interface {
	Wrap(ctx context.Context, plaintext []byte) (keyID string, wrapped []byte, err error)
	Unwrap(ctx context.Context, keyID string, wrapped []byte) ([]byte, error)
}

// Store holds the path and wrapping provider for an encrypted snapshot.
type Store struct {
	path    string
	wrapper KeyWrapper
}

// New constructs a store without performing I/O. A nil wrapper causes operations
// to fail; errors from the provider are preserved for errors.Is/As.
func New(path string, wrapper KeyWrapper) *Store {
	return &Store{path: path, wrapper: wrapper}
}

type envelope struct {
	Version    int    `json:"version"`
	KeyID      string `json:"key_id"`
	WrappedKey []byte `json:"wrapped_key"`
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ciphertext"`
}

func snapshotAAD(version int, keyID string) []byte {
	return []byte(fmt.Sprintf("tanktactics/securestore/snapshot/version=%d/key_id=%s", version, keyID))
}

func gcmForKey(key []byte) (cipher.AEAD, error) {
	if len(key) != keySize {
		return nil, fmt.Errorf("securestore: expected a %d-byte AES key", keySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func erase(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func validateEnvelope(e *envelope) error {
	if e.Version != formatVersion {
		return fmt.Errorf("securestore: unsupported snapshot version %d", e.Version)
	}
	if len(e.KeyID) == 0 || len(e.KeyID) > maxKeyIDSize || !utf8.ValidString(e.KeyID) || len(e.WrappedKey) == 0 || len(e.WrappedKey) > maxWrappedKeySize {
		return errors.New("securestore: invalid wrapped key metadata")
	}
	if len(e.Nonce) != nonceSize || len(e.Ciphertext) < tagSize || len(e.Ciphertext) > MaxPlaintextSize+tagSize {
		return errors.New("securestore: invalid snapshot nonce or ciphertext size")
	}
	return nil
}

// Load decrypts the current snapshot. A missing snapshot returns an error
// matching os.ErrNotExist. Invalid or unauthenticated snapshots return no data.
func (s *Store) Load(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(s.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxEnvelopeSize {
		return nil, errors.New("securestore: invalid snapshot file type or size")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxEnvelopeSize+1))
	if err != nil {
		return nil, err
	}
	return s.Decrypt(ctx, data)
}

// Decrypt authenticates and opens one envelope without filesystem access.
func (s *Store) Decrypt(ctx context.Context, data []byte) ([]byte, error) {
	if len(data) > maxEnvelopeSize {
		return nil, errors.New("securestore: snapshot file too large")
	}
	var e envelope
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return nil, fmt.Errorf("securestore: decode snapshot: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, errors.New("securestore: trailing snapshot data")
	}
	if err := validateEnvelope(&e); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.wrapper == nil {
		return nil, errors.New("securestore: nil key wrapper")
	}
	key, err := s.wrapper.Unwrap(ctx, e.KeyID, e.WrappedKey)
	defer erase(key)
	if err != nil {
		return nil, fmt.Errorf("securestore: unwrap data key: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	gcm, err := gcmForKey(key)
	if err != nil {
		return nil, err
	}
	plaintext, err := gcm.Open(nil, e.Nonce, e.Ciphertext, snapshotAAD(e.Version, e.KeyID))
	if err != nil {
		return nil, fmt.Errorf("securestore: authenticate snapshot: %w", err)
	}
	if err := ctx.Err(); err != nil {
		erase(plaintext)
		return nil, err
	}
	return plaintext, nil
}

// Save encrypts plaintext using a fresh random AES-256 key and atomically
// replaces the snapshot. Plaintext may be empty, but cannot exceed 64 MiB.
func (s *Store) Save(ctx context.Context, plaintext []byte) error {
	data, err := s.Encrypt(ctx, plaintext)
	if err != nil {
		return err
	}
	return atomicWrite(ctx, s.path, data)
}

// Encrypt creates an independent envelope suitable for a SQLite BLOB.
func (s *Store) Encrypt(ctx context.Context, plaintext []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(plaintext) > MaxPlaintextSize {
		return nil, errors.New("securestore: plaintext too large")
	}
	if s.wrapper == nil {
		return nil, errors.New("securestore: nil key wrapper")
	}
	key := make([]byte, keySize)
	defer erase(key)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	gcm, err := gcmForKey(key)
	if err != nil {
		return nil, err
	}
	keyID, wrapped, err := s.wrapper.Wrap(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("securestore: wrap data key: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e := envelope{Version: formatVersion, KeyID: keyID, WrappedKey: wrapped, Nonce: make([]byte, nonceSize)}
	if _, err := rand.Read(e.Nonce); err != nil {
		return nil, err
	}
	e.Ciphertext = gcm.Seal(nil, e.Nonce, plaintext, snapshotAAD(e.Version, e.KeyID))
	if err := validateEnvelope(&e); err != nil {
		return nil, err
	}
	return json.Marshal(e)
}

func privateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("securestore: parent directory must be private: %s", path)
	}
	return nil
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func atomicWrite(ctx context.Context, path string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := privateDir(dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".securestore-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := f.Chmod(0600); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDir(dir)
}

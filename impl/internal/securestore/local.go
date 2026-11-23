package securestore

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type localKeyWrapper struct {
	keyID string
	gcm   cipher.AEAD
}

// NewLocalKeyWrapper loads a 32-byte master key or exclusively creates one.
// An existing malformed, nonregular, symlinked, or non-0600 file is rejected.
// IMPORTANT: callers must check for a missing key with existing snapshot state
// before calling this constructor; see the package documentation.
func NewLocalKeyWrapper(path string) (KeyWrapper, error) {
	if err := privateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	key, err := readMasterKey(path)
	if errors.Is(err, os.ErrNotExist) {
		key, err = createMasterKey(path)
		if errors.Is(err, os.ErrExist) {
			key, err = readMasterKey(path)
		}
	}
	defer erase(key)
	if err != nil {
		return nil, fmt.Errorf("securestore: master key: %w", err)
	}
	gcm, err := gcmForKey(key)
	if err != nil {
		return nil, err
	}
	fingerprint := sha256.Sum256(key)
	return &localKeyWrapper{keyID: "local-aes256-gcm:" + hex.EncodeToString(fingerprint[:]), gcm: gcm}, nil
}

func readMasterKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() != keySize {
		return nil, errors.New("invalid master key file type, permissions, or size")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) || opened.Mode().Perm() != 0600 || opened.Size() != keySize {
		return nil, errors.New("master key changed while opening")
	}
	key, err := io.ReadAll(io.LimitReader(f, keySize+1))
	if err != nil || len(key) != keySize {
		erase(key)
		if err != nil {
			return nil, err
		}
		return nil, errors.New("invalid master key size")
	}
	return key, nil
}

func createMasterKey(path string) ([]byte, error) {
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		erase(key)
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		erase(key)
		return nil, err
	}
	success := false
	defer func() {
		f.Close()
		if !success {
			os.Remove(path)
			erase(key)
		}
	}()
	if err := f.Chmod(0600); err != nil {
		return nil, err
	}
	if _, err := f.Write(key); err != nil {
		return nil, err
	}
	if err := f.Sync(); err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	if err := syncDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	success = true
	return key, nil
}

func (w *localKeyWrapper) aad() []byte {
	return []byte("tanktactics/securestore/data-key-wrap/v1/" + w.keyID)
}

func (w *localKeyWrapper) Wrap(ctx context.Context, plaintext []byte) (string, []byte, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if len(plaintext) != keySize {
		return "", nil, errors.New("securestore: can only wrap 32-byte data keys")
	}
	nonce := make([]byte, w.gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", nil, err
	}
	wrapped := w.gcm.Seal(nonce, nonce, plaintext, w.aad())
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	return w.keyID, wrapped, nil
}

func (w *localKeyWrapper) Unwrap(ctx context.Context, keyID string, wrapped []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if keyID != w.keyID {
		return nil, errors.New("securestore: unknown local key ID")
	}
	n := w.gcm.NonceSize()
	if len(wrapped) != n+keySize+w.gcm.Overhead() {
		return nil, errors.New("securestore: invalid wrapped data key size")
	}
	key, err := w.gcm.Open(nil, wrapped[:n], wrapped[n:], w.aad())
	if err != nil {
		return nil, fmt.Errorf("securestore: authenticate wrapped data key: %w", err)
	}
	if err := ctx.Err(); err != nil {
		erase(key)
		return nil, err
	}
	return key, nil
}

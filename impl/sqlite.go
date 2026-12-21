package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"tanktactics/internal/securestore"

	_ "github.com/mattn/go-sqlite3"
)

const sqliteSchema = `
CREATE TABLE metadata (id INTEGER PRIMARY KEY CHECK(id=1), payload BLOB NOT NULL);
CREATE TABLE users (id BLOB PRIMARY KEY, payload BLOB NOT NULL) WITHOUT ROWID;
CREATE TABLE sessions (id BLOB PRIMARY KEY, payload BLOB NOT NULL) WITHOUT ROWID;
CREATE TABLE matches (id BLOB PRIMARY KEY, payload BLOB NOT NULL) WITHOUT ROWID;`

type sqliteStore struct {
	*sql.DB
	codec    *securestore.Store
	indexKey []byte
}

type metadata struct {
	Version  int
	IndexKey []byte
	Counts   [3]int
}

func counts(d Database) [3]int {
	return [3]int{len(d.Users), len(d.Sessions), len(d.Matches)}
}

// The process holds server.lock throughout initialization and normal operation.
func openSQLite(dir string, wrapper securestore.KeyWrapper) (*sqliteStore, error) {
	path := filepath.Join(dir, "state.sqlite3")
	legacy := filepath.Join(dir, "state.enc.json")
	codec := securestore.New(legacy, wrapper)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, err := os.Lstat(legacy + ".migrated"); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("missing SQLite database after migration; restore from backup")
		}
		initial := emptyDatabase()
		_, err := os.Lstat(legacy)
		migrating := err == nil
		if migrating {
			data, err := codec.Load(context.Background())
			if err != nil {
				return nil, err
			}
			initial = Database{}
			if err := decodeStrict(data, &initial); err != nil {
				return nil, fmt.Errorf("decode legacy snapshot: %w", err)
			}
			if err := prepareDatabase(initial); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err := initializeSQLite(path, codec, initial); err != nil {
			return nil, err
		}
		if migrating {
			if err := os.Rename(legacy, legacy+".migrated"); err != nil {
				return nil, fmt.Errorf("SQLite ready but could not archive legacy snapshot: %w", err)
			}
		}
	} else if err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("SQLite database must be a private regular file (0600)")
	}
	return connectSQLite(path, codec)
}

func connectSQLite(path string, codec *securestore.Store) (*sqliteStore, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: abs, RawQuery: "mode=rw&_synchronous=FULL&_busy_timeout=5000"}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &sqliteStore{DB: db, codec: codec}, nil
}

// Only publish a complete, closed database. A failed import leaves the original
// snapshot authoritative and a crash after rename never causes a second import.
func initializeSQLite(path string, codec *securestore.Store, initial Database) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".sqlite-init-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Close(); err != nil {
		return err
	}
	s, err := connectSQLite(f.Name(), codec)
	if err != nil {
		return err
	}
	defer s.Close()
	s.indexKey = make([]byte, 32)
	rand.Read(s.indexKey)
	if _, err := s.Exec(sqliteSchema); err != nil {
		return err
	}
	if err := s.Save(context.Background(), Database{}, initial); err != nil {
		return err
	}
	loaded, err := s.Load(context.Background())
	if err != nil {
		return err
	}
	if err := prepareDatabase(loaded); err != nil {
		return err
	}
	if err := s.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Opaque indexes keep usernames, match codes and session identifiers out of
// SQLite pages and journals. The encrypted record contains the original key.
func (s *sqliteStore) id(table, key string) []byte {
	h := hmac.New(sha256.New, s.indexKey)
	h.Write([]byte(table + "\x00" + key))
	return h.Sum(nil)
}

type record[T any] struct {
	Key   string
	Value T
}

func (s *sqliteStore) seal(ctx context.Context, v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return s.codec.Encrypt(ctx, data)
}

func (s *sqliteStore) Load(ctx context.Context) (Database, error) {
	d := emptyDatabase()
	var payload []byte
	if err := s.QueryRowContext(ctx, "SELECT payload FROM metadata WHERE id=1").Scan(&payload); err != nil {
		return Database{}, err
	}
	data, err := s.codec.Decrypt(ctx, payload)
	if err != nil {
		return Database{}, err
	}
	var meta metadata
	if decodeStrict(data, &meta) != nil || meta.Version != databaseVersion || len(meta.IndexKey) != 32 {
		return Database{}, errors.New("invalid SQLite metadata or unsupported version")
	}
	s.indexKey = meta.IndexKey
	if err := loadRows(ctx, s, "users", d.Users); err != nil {
		return Database{}, err
	}
	if err := loadRows(ctx, s, "sessions", d.Sessions); err != nil {
		return Database{}, err
	}
	if err := loadRows(ctx, s, "matches", d.Matches); err != nil {
		return Database{}, err
	}
	if counts(d) != meta.Counts {
		return Database{}, errors.New("SQLite record counts do not match metadata")
	}
	return d, nil
}

// Table names are fixed internal constants, never request parameters.
func loadRows[T any](ctx context.Context, s *sqliteStore, table string, dst map[string]T) error {
	rows, err := s.QueryContext(ctx, "SELECT id, payload FROM "+table)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, payload []byte
		if err := rows.Scan(&id, &payload); err != nil {
			return err
		}
		data, err := s.codec.Decrypt(ctx, payload)
		if err != nil {
			return err
		}
		var r record[T]
		if err := decodeStrict(data, &r); err != nil {
			return err
		}
		if !hmac.Equal(id, s.id(table, r.Key)) {
			return errors.New("SQLite record identity mismatch")
		}
		dst[r.Key] = r.Value
	}
	return rows.Err()
}

func (s *sqliteStore) Save(ctx context.Context, old, next Database) error {
	if len(s.indexKey) != 32 {
		return errors.New("SQLite store not loaded")
	}
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveRows(ctx, s, tx, "users", old.Users, next.Users); err != nil {
		return err
	}
	if err := saveRows(ctx, s, tx, "sessions", old.Sessions, next.Sessions); err != nil {
		return err
	}
	if err := saveRows(ctx, s, tx, "matches", old.Matches, next.Matches); err != nil {
		return err
	}
	if old.Version != next.Version || counts(old) != counts(next) {
		payload, err := s.seal(ctx, metadata{next.Version, s.indexKey, counts(next)})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO metadata VALUES(1, ?)", payload); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Unchanged users/matches retain pointer identity; sessions are value types.
func saveRows[T comparable](ctx context.Context, s *sqliteStore, tx *sql.Tx, table string, old, next map[string]T) error {
	for key := range old {
		if _, ok := next[key]; !ok {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE id=?", s.id(table, key)); err != nil {
				return err
			}
		}
	}
	for key, v := range next {
		if prev, ok := old[key]; ok && prev == v {
			continue
		}
		payload, err := s.seal(ctx, record[T]{key, v})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO "+table+" (id, payload) VALUES(?, ?)", s.id(table, key), payload); err != nil {
			return err
		}
	}
	return nil
}

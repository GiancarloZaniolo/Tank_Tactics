// Package securestore persists authenticated, envelope-encrypted snapshots.
// Each Save generates a fresh AES-256 data key; a KeyWrapper protects that key.
// Snapshot format version and key ID are authenticated alongside the contents.
//
// NewLocalKeyWrapper creates a master key if its file does not exist. It cannot
// know whether a snapshot already exists elsewhere: callers MUST check for a
// missing master key when existing state is present BEFORE calling the
// constructor, and fail rather than creating a replacement key. Corrupt or
// insecure existing key files are never replaced. Back up the master key:
// losing it makes existing snapshots unrecoverable.
//
// Key and snapshot parent directories must be private (no group/other access).
// Missing directories are created with mode 0700; existing directory permissions
// are not changed. Files are created with mode 0600. Paths must be in a trusted
// directory tree, not writable by untrusted users. Concurrent saves use atomic
// replacement with last-writer-wins semantics; there is no cross-process lock.
// Readers never observe a partially written snapshot.
//
// Cancellation is checked before committing a snapshot. Once rename commits,
// cancellation does not roll it back. A directory-sync error can be returned
// after commit: the snapshot is complete, but crash durability is uncertain.
// Encryption provides neither rollback detection nor protection against deletion.
package securestore

package dqlite

import (
	"errors"
	"strings"

	"github.com/caesium-cloud/caesium/internal/dbretry"
	"github.com/mattn/go-sqlite3"
)

// IsContentionError reports whether err is a transient dqlite/SQLite contention
// or connection-state error worth retrying.
//
// This is the single source of truth for contention classification across the
// codebase. The bounded busy-retry helpers (internal/run, internal/worker,
// internal/backfill) and the global connection-pool retry in pkg/db all
// delegate here so the matched error strings live in exactly one place.
//
// Two distinct classes are recognised:
//
//   - Direct contention (`database is locked`, `checkpoint in progress`, etc.):
//     a simple retry is likely to find the database in a non-busy state. dqlite
//     surfaces a WAL checkpoint in progress as a discrete "checkpoint in
//     progress" error rather than SQLITE_BUSY, so it must be matched by string.
//   - Connection-state poisoning (`cannot start a transaction within a
//     transaction`, `nonempty statement tail`): a previous transaction on the
//     same pooled connection failed mid-flight (typically because the implicit
//     ROLLBACK after a `checkpoint in progress` itself failed) and left the
//     connection with a still-active SQLite transaction handle, or the gateway
//     masked a failed request as a statement tail. The next call on that
//     connection then fails. With multiple pooled connections, retries are
//     likely to draw a clean one. The dqlite write pool has one connection,
//     so pkg/db rolls that session back and discards it before the next
//     attempt (#600).
func IsContentionError(err error) bool {
	if err == nil {
		return false
	}

	if sqliteErr, ok := errors.AsType[sqlite3.Error](err); ok {
		if sqliteErr.Code == sqlite3.ErrBusy || sqliteErr.Code == sqlite3.ErrLocked {
			return true
		}
	}

	// The message list is shared with callers that must not link a driver
	// (internal/auth's catalog transactions); it lives in internal/dbretry.
	return dbretry.IsLockContention(err)
}

// IsConnPoolPoisonedError matches a pooled connection that must be rolled
// back and closed. A stale transaction and a nonempty statement tail both
// leave that session unusable. Distinct from IsContentionError, which also
// covers transient busy/locked errors. Those keep the connection unless the
// single writer has been failing that way long enough for pkg/db to reset
// the session (#600).
func IsConnPoolPoisonedError(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "cannot start a transaction within a transaction") ||
			strings.Contains(msg, "nonempty statement tail") {
			return true
		}
	}
	return false
}

// IsNotLeader recognizes raft's RAFT_NOTLEADER ("server is not the leader")
// and RAFT_LEADERSHIPLOST answers, which go-dqlite surfaces only as text.
func IsNotLeader(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not the leader") || strings.Contains(msg, "not leader") ||
		strings.Contains(msg, "leadership lost")
}

# Dqlite backup and disaster recovery

Last updated 2026-12-15

Provide an operator-controlled recovery point across the catalog and all configured shards while Caesium is serving. Raft snapshots support replica catch-up. An independent encrypted export must survive losing every member. Point-in-time replay between exports and PostgreSQL backups are out of scope.

## Source-Of-Truth Note

The operator request, the database names in `pkg/db/db.go`, and the native dqlite driver define the contract. F2's storage-copy checks remain distinct.

## Progress (as of 2026-12-15)

One review PR is planned. No implementation has shipped.

### Stream Status

| Stream | Scope | Priority | Status |
| --- | --- | --- | --- |
| A | Online capture, CLI, scheduling, telemetry | Required | W1 |
| B | Local and S3 storage, retention | Required | W1 |
| C | Restore into fresh dqlite state | Required | W1 |
| D | Three-member recovery qualification | Required | W1 |

## Streams

### Stream A — Online capture and orchestration

- [ ] A1. Capture a consistent cut and authenticate the complete backup. Expose local operator commands, scheduling and metrics. Files: new `internal/dbbackup/` Go files, new `cmd/db/`, `cmd/execute.go`, `cmd/start/start.go`, `pkg/env/env.go`, `pkg/dqlite/`, `pkg/db/`, `internal/metrics/`, static CLI build tags and operator docs. Depends on: none. Verify: run the CLI against a live server, check wrong keys, telemetry and all shards.

### Stream B — Storage

- [ ] B1. Publish encrypted archives to local storage and S3 with scoped retention. Files: new `internal/dbbackup/store/`, `go.mod`, `go.sum`. Depends on: none. Verify: round trip and retention tests including failed uploads.

### Stream C — Restore

- [ ] C1. Import consistent SQLite images into an isolated new member, retaining the configured shard layout. Files: new `internal/dbbackup/recovery/`. Depends on: none. Verify: native restart, data, schema, integrity and refusal of occupied targets.

### Stream D — Disaster drill

- [ ] D1. Drive the actual CLI against three voters, remove all source processes, recover on fresh volumes and verify durable state. Files: new `test/` integration scenario, automatic discovery in the existing CI integration shards. Depends on: none for fixture development. Verify: run the real scenario locally and in CI.

## Sequencing & Dependencies

Develop against agreed archive and CLI interfaces in parallel. Integrate A–D into one PR before acceptance. The orchestrator owns shared wiring, Docker and publication.

## Verification (Run For Every PR)

Use containerized `just unit-test`, `just lint`, `just integration-test`, including the three-voter disaster drill. Exercise S3-compatible storage with a disposable endpoint.

## Acceptance Criteria

1. Restore the catalog, history and hot shards without source nodes or original addresses.
2. Refuse inconsistent, invalid, incomplete or unauthenticated archives and existing state.
3. Verify scheduled success and failure observations, scoped retention and documented recovery.

## How To Pick Up Work

Check the current PR and test evidence before updating status. Keep items open until merged.

## Cross-References

- [Kubernetes persistence](../../kubernetes-deployment.md#persistence-and-backup)
- [Distributed testing](distributed-testing.md)

# Back up and restore dqlite

Use an encrypted archive to recover Caesium after losing every voter. The recovery point is the last successful capture. Changes made afterward are lost. [Raft snapshots](distributed-execution.md#raft-log-retention) let members catch up within a cluster. Keep a separate copy of the archive and its encryption key outside the cluster's failure domain.

Backups are opt-in and require the internal Linux dqlite backend. They include the catalog, all configured hot shards and the history database. With one shard these share a single SQLite image. Back up deployment configuration, secret providers, signing keys, job files, logs and external data separately. Use PostgreSQL tooling for a PostgreSQL deployment.

## Prepare the server

Generate a random 256-bit key **once** and store it in a secret manager. For example, in a private directory on a trusted host with OpenSSL, create a new file without overwriting an existing key.

```sh
(umask 077 && set -C && openssl rand -hex 32 > backup.key)
```

Mount the same key on every member. The server reads 64 hexadecimal digits with an optional trailing newline at startup and for each backup. During rotation keep the old key until every archive encrypted with it has expired. Losing a key makes those archives unrecoverable.

| Environment variable | Default | Meaning |
| --- | --- | --- |
| `CAESIUM_BACKUP_KEY_FILE` | unset | File containing the key. Required for either export mode. |
| `CAESIUM_BACKUP_SOCKET` | unset | Absolute path for the optional local operator socket. Its parent directory must already exist and be private to the service account. |
| `CAESIUM_BACKUP_SCHEDULE` | unset | Five-field UTC cron expression or an interval such as `@every 6h`. The minimum interval is one second. |
| `CAESIUM_BACKUP_DESTINATION` | unset | Dedicated directory or `s3://bucket/prefix` for this cluster. Set together with the schedule. |
| `CAESIUM_BACKUP_KEEP` | `7` | Positive number of scheduled archives to retain at the destination. |

For manual exports, start the server with these additional variables. The socket is mode `0600`. Access to it grants permission to request encrypted exports and briefly reserve database writers. No public API route is added.

```sh
export CAESIUM_BACKUP_SOCKET=/run/caesium/backup.sock
export CAESIUM_BACKUP_KEY_FILE=/run/secrets/caesium/backup.key
```

## Take a backup

On a running member with the socket enabled, run one of these commands as the service account. Use a new output name each time.

```sh
caesium db backup --socket /run/caesium/backup.sock --output /mnt/offsite/manual.cdb --json
caesium db backup --socket /run/caesium/backup.sock --output s3://backups/production/manual.cdb --json
```

The CLI can use `CAESIUM_BACKUP_SOCKET` instead of the flag. It verifies the server's ciphertext checksum and writes using the CLI process's storage access. A successful command returns the capture time, shard count, database names, archive size and SHA-256. Record this summary separately. Local publication requires a filesystem supporting hard links and directory sync. Files are mode `0600`. An existing output is never overwritten.

The member locates the leader and reserves each SQLite writer in a fixed order with `BEGIN IMMEDIATE`. Once all reservations are held, it captures the committed images from the leader. Readers can continue. Writes may encounter contention or time out, so schedule captures during quieter periods. The server checks the combined size before reserving writers and again under reservation. A busy shard releases earlier reservations before a short backoff and retry within the 30-second capture deadline. Each attempt allows 1.25 seconds for reservations and dumps, plus 350 ms for rollback. Slow dumps fail the backup so writers can resume. Writer reservations are released before SQLite integrity, foreign-key and schema checks, AES-256-GCM encryption and upload. A failed capture or validation leaves retention untouched.

The current format supports up to 1,024 hot shards and **256 MiB of SQLite images combined**, including unused pages. Native dumps and encryption buffer the data in memory. Allow several times the aggregate size in free memory on the exporting member and the restore host. The leader also needs space for a native dump. For larger installations maintain storage-level backups. Archives represent committed database state at one instant. They provide neither point-in-time replay nor coordination with external effects.

## Schedule and monitor

Configure all members identically. For example, to run daily at 02:15 UTC and keep 14 backups, set the key file above and add the following.

```sh
export CAESIUM_BACKUP_SCHEDULE='15 2 * * *'
export CAESIUM_BACKUP_DESTINATION=s3://backups/production/scheduled
export CAESIUM_BACKUP_KEEP=14
```

Only the local leader takes scheduled backups. Intervals align to multiples since the Unix epoch, so `@every 6h` runs at 00:00, 06:00, 12:00 and 18:00 UTC regardless of restarts or changes of leader. Use synchronized clocks and a shared destination reachable from every potential leader. A local directory on each member produces separate retention histories. A missed interval during downtime or failover is not replayed. An overlapping request on the same member fails. A leadership change can interrupt an export. Check the next scheduled success.

For S3 the AWS SDK uses its standard credential chain and region configuration, defaulting to `us-east-1`. Set `AWS_ENDPOINT_URL_S3` for an S3-compatible service using path-style addressing. Use TLS. The endpoint must implement conditional PUT with `If-None-Match: *`. Grant write access for export, read access for restore and for verifying ambiguous PUT responses, and ListObjectsV2 and delete access for scheduled retention. After a 412 response, Caesium reads back the object and reports success only if its size and SHA-256 match the exact encrypted upload. Scope permissions to the cluster's prefix. Keep an independently protected copy if the server can delete old backups.

After a successful write, retention lists only directly contained, generated names of the form `caesium-<UTC timestamp>-<UUID>.cdb` and removes the oldest by capture time. Manual output names matching that pattern are reserved. A pruning failure reports failure even if the archive was uploaded. Inspect storage before retrying. Object versioning and lifecycle rules may retain older versions.

Scrape `/metrics` on every member. Alert on an increase in `caesium_db_backups_total{mode="scheduled",result="failure"}` and on an absent or stale `max(caesium_db_backup_last_success_timestamp_seconds{mode="scheduled"})` beyond your expected interval plus a margin. Process restarts reset these metrics. Check `caesium_db_backup_last_size_bytes` and `caesium_db_backup_duration_seconds` for growth. Manual success counts the server's socket export. Use the CLI exit status to confirm destination publication.

## Recover after total loss

1. Fence all old members, workers and incoming triggers. Preserve existing volumes for investigation. Restrict the replacement cluster's access to external systems while reconciling tasks. Starting Caesium can resume work from the restored state, including schedules and queued runs. An external action may have completed after the recovery point.
2. Use a trusted archive and the matching key with the same Caesium version on Linux. Use an existing private parent directory on the target filesystem. The target itself must be absent, even if empty. Run as the account that will own the new member.

   ```sh
   caesium db restore --input s3://backups/production/manual.cdb \
     --key-file /run/secrets/caesium/backup.key \
     --data-dir /var/lib/caesium/recovered --json
   ```

   A local archive path also works. The command authenticates the complete archive before creating a node, rebuilds the SQLite schema and rows in a private sibling directory, verifies integrity and foreign keys, then publishes the closed single-voter member with a no-replace rename. Use a filesystem supporting `RENAME_NOREPLACE`. Allow space for unencrypted native database files and Raft logs. After an abrupt interruption inspect any private `.caesium-restore-*` staging directories before cleanup. Treat them like database volumes. A failed final directory sync can leave a published target. Inspect it before retrying.

3. Compare the returned checksum and capture time with the saved summary. Start **only the restored seed** with its new address, no old peers and the returned shard count. For a two-shard archive, for example, run the following with your normal deployment configuration.

   ```sh
   CAESIUM_DATABASE_PATH=/var/lib/caesium/recovered \
   CAESIUM_DATABASE_SHARDS=2 CAESIUM_NODE_ADDRESS=10.0.0.10:9001 \
   CAESIUM_DATABASE_NODES='' CAESIUM_DATABASE_BOOTSTRAP_PEERS='' caesium start
   ```

4. Wait for `/health/ready`. Join replacement members one at a time, each with its own empty directory, unique reachable address, the same shard count and `CAESIUM_DATABASE_NODES=10.0.0.10:9001`. The replicated catalog rejects a conflicting shard count before migration. Never restore the same archive separately into each voter.
5. Verify the expected addresses, voter count and quorum in `/health` from every member. Check jobs, recent runs and a controlled write. Reconcile outstanding external effects, re-enable traffic and confirm a new off-cluster backup.

Rehearse this procedure in isolation. The integration suite's `TestDBBackupDisasterRecovery` exercises a full three-voter loss, fresh membership, restored data in each database, new writes, scheduled retention and storage failure reporting.

# internal/lifecycle

The project lifecycle: `Engine` (the `Manager`) owns the order of registry rows, sealed
secrets, units, fleet tenants and routes; `PostgresPlane` (the `DataPlane`) runs a
project's PostgreSQL, GoTrue and PostgREST as units of a `units.Supervisor`.

## Create

1. Registry row `COMING_UP`; credentials generated (or `CreateRequest.Keys` reused) and
   sealed into `project_secrets`. Then the settings a new project starts with are saved
   (`projectconfig.NewProjectAuth`: `mailer_otp_exp` 3600, hosted's hour, where GoTrue's own default
   is a day), so that the units render them at their first start. A failed create that is created
   again (`Recreate`) keeps what its row has, and an Engine without a settings store skips the step.
2. `PostgresPlane.Create`: directories, `pg_hba.conf` and the pgsodium root key outside
   PGDATA (0600), then `bin/supabase-postgres-start` with these server arguments:
   `-p <port>`, `listen_addresses=127.0.0.1`, `unix_socket_directories=<project>/postgres/sock`
   (mode 0700), `hba_file`, `wal_level=logical`, `archive_mode=on`, `archive_command`,
   `archive_timeout`, and the project's compute size (see [Compute sizes](#compute-sizes)).
   A new project is Micro: 256MB `shared_buffers`, 60 connections, a 1 GB memory cap.
   - `internal/app` passes `backup.ArchiveCommandFor` and `[backup] archive_timeout_seconds` (default
     300; the plane falls back to 900 s without it). Under systemd the command uses the relay form
     `--socket <state>/projects/<ref>/wal/r.sock` and drops `SUPAVISE_CONFIG` from the unit's
     environment; otherwise it passes `--config` when the daemon loaded a non-default file.
   - The launcher initializes PGDATA and runs the artifact's roles and migrations once. Role passwords
     (`postgres`, `supabase_admin`, `authenticator`, `supabase_auth_admin`, `supabase_storage_admin`,
     `supabase_replication_admin`) are then set over the unix socket as SCRAM-SHA-256 verifiers computed
     in Go, with statement logging silenced for that session (the artifact logs DDL, so a plaintext
     `alter role` would land in journald). `POSTGRES_PASSWORD` is in `postgres.env` only while the data
     directory is not initialized.
   - `CreateRequest.Seed` replaces initdb and role setup and requires `CreateRequest.Keys` (the seeded
     cluster's own credentials).
3. GoTrue (`bin/auth migrate`, then `bin/auth`) and PostgREST, each health-checked with a
   real request (`/health`, `/`).
4. The Data API step (`dataapi.go`, below): the revoke of the default privileges, the schema `api` when asked for, and
   the recorded decision. A failure here is `INIT_FAILED` like any other stage.
5. `fleet.Fleet.EnsureTenant` (skipped while the fleet is empty), `PutRoute` for
   `<ref>.api.<domain>`, the nightly backup timer (`Options.Timers`, systemd backend only), status `ACTIVE_HEALTHY`.

Any failure after the row exists stops and removes units and data, removes tenants and
route, and leaves the row `INIT_FAILED` with an event that carries the cause. The exception is
`ErrClusterExists` (the project directory already holds a cluster, for example an orphan after a
registry restore): Create refuses before writing anything, leaves the data alone and forgets the row.
Mutating operations on one ref are serialized by a mutex in the process and, with the Postgres
registry, by a session-level advisory lock, so the CLI and the daemon cannot, say, delete and resume
the same project at once.

`pg_hba.conf` is ours, not the artifact's: the artifact trusts all loopback connections,
which on a shared host means every local user. Ours trusts `supabase_admin` on the unix
socket only (the directory is private to the `supavise` user) and requires scram-sha-256 on
TCP. The socket is how Supavise reaches its own registry before it can decrypt any secret.

`pg_cron` runs its jobs in background workers (`cron.use_background_workers=on`,
`cron.database_name=postgres`, `cron.max_running_jobs=8`, `max_worker_processes=16`; see `cronSettings`). Hosted uses a libpq connection
to localhost that its pg_hba.conf trusts; ours does not trust loopback, so a libpq job would fail.
Workers need no connection, pg_hba rule or network, so they also work behind a branch's egress filter.
A saved `max_worker_processes` overrides the 16 (applied at the next restart); the Postgres settings
save refuses a value below 10 (`cron.max_running_jobs` plus two slots for pg_cron's launcher and pg_net's
worker). A value of 4 to 9 saved before that rule stays in force, and a job that cannot get a worker
then fails to start.

## Data API defaults

Hosted Supabase no longer grants new tables to the Data API roles: since 2026-05-30 a new project revokes the default
privileges of `public` for `postgres`, and it applies that to the projects it already runs on 2026-10-30
(<https://supabase.com/changelog/45329-breaking-change-tables-not-exposed-to-data-and-graphql-api-automatically>). `dataapi.go`
does the same. `RevokeDefaultPrivilegesSQL` revokes select, insert, update and delete on tables and usage and select on
sequences (the changelog's two statements), and runs the two function statements of Studio's own switch for the same setting
(`buildDefaultPrivilegesSql('revoke')` in pg-meta; the changelog is silent on functions). Those two do not lock functions
down: PostgreSQL gives EXECUTE on a new function to PUBLIC globally, and a per-schema default privilege cannot take it away, so a
new function stays callable through `rpc`, on hosted too. Objects that exist keep their grants.

- **Create.** `CreateRequest.DataAPI` (`DataAPIOptions`) is the choice; its zero value is hosted's default (revoke), so a caller
  that says nothing gets it. After the cluster is up, `PostgresPlane.ApplyDataAPI` (the optional capability `DataAPIPlane`, part
  of `FullPlane`) runs the statements as `supabase_admin` in one transaction, on a primary only (`ErrNotPrimary` in recovery),
  and the Engine records the decision in `supavise.project_data_api` (`registry.DataAPIStore`, migration 1400): `granted` or
  `revoked`, with its source (`create`, `upgrade`, `copy`). `ExposeNewTables` keeps the grants. `APISchema` also creates the
  schema `api` (owner `postgres`, usage for the three roles; the dialog "Switch the default API schema" of Studio does the same).
  `ExposedSchemas` is saved as the project's PostgREST `db_schema` (through `Settings` when it is a `SettingsWriter`, which
  `*projectconfig.Manager` is) once the schemas exist, and PostgREST restarts on it (`ConfigPlane.ReconfigureService`):
  PostgREST first starts on the default schemas because it will not start on one that is missing, and `ApplyDataAPI` fails
  the create when a listed schema does not exist (`DataAPISetup.MustExist`). `ParseExposedSchemas` maps the create body's
  list: omitted keeps the default, `[]` (the Data API off) exposes `graphql_public` only, because PostgREST falls back to
  `public` for an empty list and a node cannot switch it off.
- **Seeded creates.** A restore as new and a data branch hold the source's database, default privileges included, so no SQL runs.
  `DataAPIOptions.CopyFrom` names the source and its row is copied (`copy`); a data branch cloned from the live parent sets it.
  `CopyChoice` is the decision a backup manifest recorded; a restore as new sets only this, never `CopyFrom`, because the source's
  row as it is now can say `revoked` (the node upgraded after the backup) while the restored database still has the old grants.
  With neither, the new project has no row and is converged like an existing one.
  A schema-only branch is a fresh create: `internal/branching` passes `ExposeNewTables` from the parent's row before the
  migrations replay.
- **Existing projects.** `Engine.ConvergeDataAPI` lists the running projects without a row and applies the revoke once
  (`convergeLocked`, source `upgrade`, event `project.data_api_defaults_revoked`); a failure records nothing and is tried
  again, and is the event `project.data_api_defaults_failed` once per distinct message and hour, not at every pass. A cluster in
  recovery (`ErrNotPrimary`) and a home node on an older release (`ErrPeerBehind`) are waited for with no event. A project with
  a row is never touched again, and a pass does not even take its lock, so a user who rolled the revoke back with SQL keeps the
  rollback across restarts and upgrades. Only an in-place restore rewrites a row (next bullet). A project whose lock another operation holds is skipped after `convergeLockWait` (10 s)
  and tried at the next pass. A paused project is done by `resume`.
  The leader's Engine drives every project, through the plane router for one homed on another node (`apply_data_api` on the
  peer plane path, see `internal/placement`); a follower's Engine, whose registry is read-only, does nothing. `internal/app`
  runs it after the projects start, skips it while a node upgrade runs in any phase, `rolling_back` included, as long as
  its process is alive (an upgrade that fails rolls the node back to a release that does not know the change), skips it for a
  day after an upgrade ended in phase `failed` (the node stays on the new release and the operator chooses between fixing
  forward and restoring the system cluster for `supavise rollback`; a revoke made meanwhile would outlast that rollback, since
  the project databases are not part of the restore; the marker's modification time dates the failure, a later upgrade replaces
  the marker, and the hold ends by itself after a day), and repeats it:
  after 5 minutes, then 15 minutes, then every hour while a project stays undone, and every hour otherwise. A create whose
  home node is on an older release goes on without the revoke (a warning) and is converged later; a create that needs the
  schema `api` or an exposed list fails with `ErrPeerBehind`.
- **In-place restore.** The restored cluster holds the default privileges of its backup, and the row lives in the registry,
  which the swap of the data directory does not touch. So the backup decides, as for a restore as new, never the row as it is
  now: `backup.Service` hands the manifest's `project.default_privileges` to `Engine.RestoredDataAPI` (the optional
  `DataAPIRestorer` capability of the Manager) once the restored cluster has started and left recovery, before the base
  backup that follows a restore. `granted` or `revoked` becomes the row (source `copy`), with no SQL: the database already
  holds it. Empty (a backup from before the step, or with no project block) deletes the row and converges the project at
  once (`convergeLocked`, source `upgrade`), the revoke runs once on the restored database, and the project is looked at by
  the next pass if the cluster is still in recovery or fails. Either way a row exists from then on, so SQL a user runs after
  the restore keeps its effect. It runs for a point in time and for a base backup, through `supavise backups restore` and
  through Studio (`Restore.Run`). A restore that is rolled back (the original data returns) leaves the row alone; a failure
  to write it is the event `restore.data_api_failed` and the restore stands. A point in time after a rollback the user made
  by hand, restored from a base backup that recorded nothing, is revoked once more, as a restore as new of that backup is.
- **The row is a record of what Supavise did, not of the database.** SQL a user runs changes the database and leaves the row alone.

## Other operations

- `Pause`: the shared services are asked to let go of the project's database (`fleet.Quiescer`), then
  PostgREST, GoTrue, PostgreSQL stop in that order; `INACTIVE`; route and tenants stay. `Resume`
  reverses it and stops what started if it fails. Once the cluster answers, `Resume` also applies what
  was saved while paused and no unit renders: Postgres settings (`ALTER SYSTEM`) and Storage and
  Realtime tenant settings. A failure there is recorded as `project.config_apply_failed` and does not
  undo the resume. `PauseWith(ctx, ref, PauseOptions{Reason})` is `Pause` with a reason: `Pause` is the
  owner's (reason empty), and the branching service pauses a branch nobody uses with `registry.PauseIdle` and
  stops a branch that still carries its parent's credentials with `registry.PauseQuarantine`; only an idle pause
  is ever started by the node (`registry.WakesByItself`). The reason is written to `supavise.project_pause` (`registry.LifecycleStore`, migration 1520) **before** the
  status leaves `ACTIVE_*`, so whoever sees `INACTIVE` finds it; a pause with a reason is refused when the registry
  cannot record it (an idle pause would never wake; the branching service then stops a quarantined branch as an
  owner's pause), an owner's pause goes ahead and only logs. `Resume` removes
  the record once the project runs again (a failed resume keeps it, so the next request tries again), and a
  `KeepRecord` delete removes it. Before `Resume` starts Postgres it waits at most three seconds for nothing to
  listen on the project's database port (`awaitDatabasePort`): a branch asleep for idleness has the branching
  service's wake gate there, which closes the moment the status leaves `INACTIVE`. The final backup of a paused
  project waits the same way. A project homed on another server is not waited for: its canonical port is the
  mesh forwarder to the home, which listens whatever the status.
- `Delete`/`DeleteWith`: final base backup through `BaseBackuper` (skipped for `INIT_FAILED` projects and
  with `SkipFinalBackup`; a paused project's database is started just for it), then tenants, route,
  units, data, the project's Storage objects (`<state>/system/storage/objects/stub/<ref>`) and the
  registry row; with the S3 Storage backend (`[fleet] storage_backend = "s3"`) it also empties the project's
  `<ref>/` prefix in the bucket through `Engine.SetObjectRemover` (`storagemigrate.ObjectRemover`, set by
  `LifecycleOptions.Objects`), and a failure there is recorded as `project.storage_cleanup_failed` without
  keeping the project. A failed backup keeps the project, except `ErrNoRestorableState` (a restore-as-new
  clone with no base backup): the delete records `project.final_backup_skipped` and goes on. A failure
  after the backup leaves `GOING_DOWN`, and a repeated delete resumes from the recorded step
  (`project.delete_started`, `project.delete_backup_done`) without a second backup.
- `RotateKeys`: new JWT secret, legacy and opaque keys; database passwords unchanged; GoTrue and
  PostgREST restart, fleet tenants update, then the PostgREST of the project's read replicas restarts
  on its nodes (see Replicas); previous keys are restored on error.
- `SetJWTSecret` (`JWTSecretSetter`): the project's JWT secret becomes the one given, the legacy `anon` and
  `service_role` keys are signed with it again, everything else stays (the publishable and secret keys, the
  passwords). `RotateKeys` and `SetJWTSecret` share `applyKeys`: the keys are sealed, GoTrue and PostgREST
  restart on them, the fleet tenants update, and the previous keys are restored on error (a
  `*JWTSecretError` names the step: store, restart or tenants). When putting the previous keys back fails
  too, `applyKeys` reports it (each failure is logged with the ref) and the error says the previous keys
  could not be restored (`JWTSecretError.NotRestored`; the text of `RotateKeys` changes the same way): the
  registry, a unit or a tenant may then hold the new keys. A paused project only stores the keys (its
  replicas that run still get them, see Replicas). The secret the project already has changes nothing on
  the primary and updates the replicas again. After `applyKeys` has succeeded both end with
  `updateReplicaKeys`, which restarts the PostgREST of the read replicas; a replica that cannot be updated
  comes back as a `*ReplicaKeysError`, with the keys, and does not undo the change (see Replicas). Not done
  here, because the engine does not own it: the Edge Functions environment (the API writes it through
  `Deps.Functions`, `rotate-keys` through `syncFunctions`).
- `Health`: unit state plus SQL ping, GoTrue `/health`, PostgREST `/`; moves `ACTIVE_HEALTHY` and
  `ACTIVE_UNHEALTHY` to match.
- `StartActive`: starts every active project (after a reboot or `supavise system stop`), one at a
  time, re-reading each project after taking its lock. Before the cluster starts, `PostgresPlane.prepare`
  creates `projects/<ref>/wal/` (bind-mounted read-only into the Postgres unit) and
  `PlaneOptions.ArchiveReady(ref)` has the daemon serve the project's WAL relay socket.
- `Recover`: run once by the daemon before `StartActive`. A crash in the middle of an operation
  leaves a project in a status nothing else would move. Each move is a `project.recovered` event.

  | Found | Becomes |
  |---|---|
  | `PAUSING`, or `COMING_UP` or `RESTARTING` with a route | `INACTIVE` (units stopped) |
  | `COMING_UP` without a route (a create that never finished) | `INIT_FAILED` |
  | `GOING_DOWN`, backup step settled | removal finished, no second backup |
  | `GOING_DOWN`, cut off during the backup | back to the status it had (a paused one is stopped again) |
  | `GOING_DOWN` with no recorded events (an older version) | only logged, naming `--skip-final-backup` |
  | `RESTORING` | not touched |
  | `RESIZING` | `INACTIVE`, flagged for `ResumeRecovered`, which starts it on the size the registry holds (the new one: the record is written first) |
  | `UPGRADING` | stopped and set `ACTIVE_UNHEALTHY` when nobody runs its upgrade any more; left alone while another process holds it (see [Service versions and project upgrades](#service-versions-and-project-upgrades)) |

  A restart (the API's pause and resume) cut off after the pause is flagged `Recovered.Resume`, and
  `ResumeRecovered` brings the project back.
- Backup timers: with the systemd backend the Engine starts `supavise-basebackup@<ref>.timer` when a
  project becomes active and stops it on pause and delete (`Options.Timers`; failures are logged, never
  fatal). The timers are not enabled for boot; `supavise serve` starts the system project's timer and
  the prune timer at boot.
- Region: `CreateRequest.Region` is kept when it is an AWS region code, otherwise the configured
  `region` (default `us-east-1`) is stored: an unknown region breaks Studio's project list.

### In-place restore

`restore.go`. `Engine.BeginRestore` (the optional `DatabaseRestorer` capability; the Management API's
backup routes use it) moves an `ACTIVE_*` or `RESTORE_FAILED` project to `RESTORING` under the project
lock and returns a handle whose `Run` calls the backup service's `RestoreInPlace` (`InPlaceRestorer`,
through `Options.Backup`; `ErrNoRestorer` when the backend does not open).

- The service pauses and resumes the project through this Engine with a context marked as a restore;
  `Pause` and `Resume` then accept `RESTORING` and leave the status alone.
- `BeginRestore` first checks that the disk can hold the restored copy next to the current data
  (`ErrInsufficientDisk`, 409 through the API; skipped when the free space cannot be read).
- Before that, inside the backup service, the project's Data API row follows the restored backup
  (`RestoredDataAPI`, see the Data API section; it takes the project lock, not the status).
- After a restore that worked, `Run` sets the cluster's role passwords to the registry's again (a
  failure is recorded as `restore.passwords_failed`; the restore stands) and prunes leftovers of earlier
  restores: the newest `data.pre-restore-*` stays, older ones and all `data.failed-restore-*` go. After
  a failure only older `data.failed-restore-*` go.
- `Run` settles the status: `ACTIVE_HEALTHY` after a restore, `RESTORE_FAILED` after a failure, whether
  or not the original data is running again. `Health` leaves `RESTORE_FAILED` alone; another restore,
  `Pause` (then `Resume`) and `Delete` move the project on.
- Every other operation refuses a `RESTORING` project (`ErrInvalidState`). `Delete` also refuses one
  whose restore runs in this process; a project left `RESTORING` by a stopped daemon can be deleted.
- The event is `restore.requested`.

## Service versions and project upgrades

A project runs the versions in `registry.Project.Versions` (service name to slim-services release
tag; `postgres`, `gotrue`, `postgrest`). A new project records the node's pins
(`internal/versions/versions.yaml`), and the plane renders its units from the project's own versions,
so a Supavise release that moves the pins changes no running project. A service with no recorded
version runs the node's pin, and the system project always runs the pins. A version whose artifact is
not on disk fails the render with `ErrNotFetched` and names `supavise projects upgrade <ref>`.

`Engine.CollectArtifacts` (`supavise artifacts gc`, and after a successful `projects upgrade`) removes
only artifacts that none of these keep: a project that runs it or is being upgraded to it; the node's
pins; the newest recorded release's pins; the pins of the last `[upgrade] keep_releases` releases
(default 3: the current release and the two before; written at daemon start).

`Engine.UpgradeProject(ref, target)` (`BeginUpgrade` + `Run`; the `ProjectUpgrader` capability the
Management API and the CLI use) moves a project to other versions, the node's pins by default, on the
same data directory. It follows hosted Supabase's flow (the project is `UPGRADING` with a tracking id and
a progress Studio draws, a failure brings the original back online) but is a restart on other binaries,
not a `pg_upgrade`: the services change by minor release inside one Postgres major version, which does
not change the on-disk format.

1. `BeginUpgrade`, under the project's lock, accepts only an `ACTIVE_HEALTHY` project on a node with a
   backup service, with something to change, the same Postgres major version, and no service moving to
   an older release (`ErrInvalidState`, `ErrNoBackupEngine`, `ErrUpgradeNotNeeded`,
   `ErrUpgradeUnsupported`; nothing changes on a refusal). It claims the ref (advisory lock
   `supavise:upgrade:<ref>` on a connection of its own, released when the process dies), writes the
   `project_upgrades` row (the tracking id), sets `UPGRADING` and records `project.upgrade_started`.
2. `Run` fetches and verifies the target artifacts, checks the installed extensions when the Postgres
   release changes (see [Extensions](#extensions)), and takes a base backup with the reason
   `pre-upgrade` while the project serves. A failure here ends the upgrade before any service is
   touched: the project returns to its status and the row says `failed`.
3. Under the lock: the extension check again, and the nightly backup timer stops. With a new Postgres
   release the shared services let go of the database and all three units restart from the target
   versions (database first); otherwise only GoTrue and PostgREST restart and the cluster keeps serving.
   Each unit answers a real request before the next starts, then every service is health checked and,
   after a Postgres change, every installed extension's code must load.
4. One `UpdateProject` records the target versions and `ACTIVE_HEALTHY`.

A failure in step 3 renders the previous versions again (recorded explicitly, so a project that had
none does not float onto the release that just failed), starts and health checks them, and records
`project.upgrade_failed` and the status row. If the rollback fails too the project is `ACTIVE_UNHEALTHY`
and the error names the pre-upgrade backup. The nightly backup timer starts again whenever PostgreSQL
runs after the rollback.

The unit requests of step 3 (`units.Supervisor` `Stop`, `Start`, `Status`, the limits) are sent again when the systemd bus drops them without an answer, so a request dropped before systemd queues it is not a failed upgrade (a drop after it queued the job still waits for the request's context) (`internal/units/README.md`). `projects upgrade <ref>` acts on that project alone (`selectProjects`); a node-level revert runs one such command per project.

**Alerts.** The Engine cannot import `internal/alerts` (alerts read the node's health through this
package), so each upgrade event also goes to `Options.UpgradeNotify`, a hook that receives an
`UpgradeNotice` (event, ref, tracking id, the service moves in words, backup id, and for a failure the
error code, the cause and the outcome: `nothing was changed`, `rolled back to the previous versions`,
`the rollback failed too: ...` or `interrupted`). It is called after the registry event is recorded,
from the six places that record one: `BeginUpgrade`, a successful `swap`, `failed` (every failure
path), `settleUpgradeRows` and `recoverUpgrade` (a dead runner; the notice has `Settled`). The daemon
sets it (`internal/app`: `upgrade_started`, `upgrade_succeeded` and `upgrade_failed` alerts); the CLI
does not, because `supavise upgrade` reports a node's upgrade as one (`internal/nodeupgrade`), not as a
message per project. The hook must not block.

**A rollback does not restore the data directory.** Minor releases do not change the file format, so the
previous binaries read what the new ones left. GoTrue's (and Storage's) migrations only go forward, so an
older GoTrue can meet a schema a newer one migrated: the pre-upgrade base backup is the way back for the
data (`supavise backups restore`), and its id is in the error, the events and the status row.

**Dead runners.** `projects upgrade` ignores SIGHUP and SIGPIPE, so a dropped SSH session does not end
it; SIGKILL, the OOM killer or a daemon restart can. A project that is `UPGRADING` with the advisory
claim free lost its runner: `Recover` (at the daemon's start) and `SettleUpgrades` (every 2 minutes)
stop its units, mark the upgrade failed, and start the project on the recorded, previous versions as
`ACTIVE_UNHEALTHY`. An upgrade that died before it touched a unit (the artifact fetch or the base
backup) only has its row marked failed and the project set `ACTIVE_HEALTHY`; so does one whose row is
already `failed` before the stopping step, which is what a `BeginUpgrade` leaves whose write of the
`UPGRADING` status lost its answer. `BeginUpgrade` itself puts the status back when that write returns
an error: a context that ends while the registry answers (the stop signal `supavise upgrade` sends its
worker) can cut the answer and keep the write, and a project left `UPGRADING` with no runner would have
its units, the cluster included, stopped by the next `Recover`. While the claim is held they
leave the project alone. The same pass closes a row that still says running on a project that is not
`UPGRADING`: `done` when the project runs the row's target versions, `failed` otherwise. An operator
needs to do nothing beyond waiting for the next pass or restarting the daemon; with no daemon,
`supavise serve` settles it at start.

Progress values and error codes (`1_started` through `9_completed_upgrade`, `1_upgraded_instance_launch_failed`
through `8_upgrade_completion_failed`) are hosted's names, which describe a `pg_upgrade` onto a new
instance; Studio draws them under its own labels, and the constants in `upgrade.go` say which stage each marks.

`Engine.UpgradeEligibility` answers for the node's pins: the changes, whether PostgreSQL restarts, an
estimated downtime (about 3 minutes without a PostgreSQL restart, 15 with one; the base backup does not
count) and blockers. A project homed on another node (`registry.Project.NodeID` is not `Options.NodeID`) is answered with
one blocker, `BlockerElsewhere` ("the project is homed on node n2; upgrade it there"): an upgrade renders and restarts
the project from the artifacts and the data directory of the node it runs on, and `supavise upgrade`
runs on every node over the whole registry. Blockers: not `ACTIVE_HEALTHY`, another Postgres major version, a service the
project runs a newer release of than the target (`CompareTags` orders tags by upstream version, then
packaging revision; tags it cannot order are refused too), no backup service, the system project, and an
extension the target release cannot serve. `Rollout` (`rollout.go`) runs many upgrades for
`supavise projects upgrade --all`: `[upgrade] canary_projects` (default 1) one at a time, then
`[upgrade] batch_size` (default 5) at once, halting at the first failure.

### What a node upgrade adds

`supavise upgrade` (`internal/nodeupgrade`) drives `Engine.UpgradeProject` through the CLI.
`projects upgrade --all --to <service>=<tag>...` moves a project only to the releases named
(`--include-postgres` names PostgreSQL). `--allow-older` permits the one move to an older release, used
by `supavise rollback` (tags that cannot be ordered stay refused). `--reuse-backup-since` (hidden) takes
a completed base backup finished after that time as the pre-upgrade backup.

Making a release take effect on running units:

- `startAPI` (GoTrue and PostgREST, at every start) stops a running unit whose rendered files changed,
  so the `Start` after it runs the new files.
- While `supavise upgrade` moves the node forward the daemon holds restarts back (`DeferRestarts`) and
  the upgrade's rollout does them, with a canary and a stop at the first failure. The system cluster is
  not deferred.
- A held-back restart leaves a mark (`<svc>.held`, next to the unit's env file) with the digest of the
  files the process started with. The rollout restarts a unit that has a mark or whose files are newer
  than its process (`PendingRestart`, `RestartPending`); restarting a project's PostgreSQL stops its
  GoTrue and PostgREST first. A look that renders new files for a running unit (`PendingRestart`, which the
  rollout calls before `RestartPending`) leaves the mark itself, so the second look finds the restart
  still owed: a daemon that started while the project was `UPGRADING` skipped it and held nothing back.
  Both look at projects homed on this node only (`PendingRestart` answers no for any other, and
  `RestartPending` refuses it: on a node that holds a replica of the project they would render the
  primary's files over the replica's units). A setting an Owner saved without restarting leaves no mark,
  so the rollout does not restart a cluster for it. `projects upgrade --all --restart-changed` (hidden) puts such
  projects in the same canary and batch order as the ones whose release moves.
- On rollback, a unit whose files render back to the mark's digest keeps running (nothing restarts, the
  mark is removed). A daemon start with a mark left (a rollout cut short) leaves a PostgreSQL cluster
  alone, restarts GoTrue and PostgREST, and leaves the cluster to `supavise upgrade`.
- `Engine.EnsureTenants` registers every active project with Supavisor, Realtime and Storage again once
  the shared services and projects have started (a writable Engine registers the projects homed on other
  nodes too, because the shared services run on the leader; a follower's registers its own), and each
  project's replicas that are up as tenants of their own (`fleet.TenantSpec.ReplicaID`). The tenants' fingerprints include the release tag of
  Storage and Realtime (`internal/fleet`), so after a release moved either of them each tenant is sent
  once more, which runs the new release's tenant migrations in every project's database; with nothing
  changed it sends nothing.

### Extensions

A Postgres upgrade swaps the binaries under the same data directory, and extensions keep their catalog
version and the shared library their functions name. A release that drops either leaves an extension
broken while the cluster starts and answers, so `extensions.go` checks, only when the Postgres release
changes:

- Before anything is touched (planning, after the artifact is fetched, and under the lock): every
  extension of every database that accepts connections must have a control file in the target
  artifact, a library (`module_pathname`, or `<extension>-<version>` for versioned shared-object builds
  such as `wrappers`), and its version's own script or a chain of update scripts to the release's default
  version. A finding is a blocker of type `unsupported_extension`, which Studio lists as an issue to
  resolve; when the project's current release has a newer version than the installed one, the message
  tells the owner to run `ALTER EXTENSION <name> UPDATE` while the project still runs it, and when it
  does not (nothing to update to), the message says that UPDATE cannot help and names the other two
  ways: stay on the current release, or drop (without CASCADE) and create the extension again. Planning only notes a release that is not on disk yet or a cluster that
  does not answer; the upgrade itself refuses both.
- After the new cluster starts and before the versions are recorded, `VerifyExtensions` runs Postgres's
  C-function validator (`fmgr_c_validator`) on every C function an extension owns. A failure rolls the
  upgrade back.

An upgrade never runs `ALTER EXTENSION UPDATE`: the owner updates extensions once the project is on the
new release. A GoTrue or PostgREST upgrade skips these checks.

The library rule follows what the project already does when the current release is known: an extension
needs its library on the target if the current release ships it, and runs without one if it does not
(`pgmq` 1.5.1 is plain SQL and its control file still names `$libdir/pgmq`, which no release ships; the
first version of this check refused every project with pgmq). When the current release is not known, an
extension whose install script of the installed version mentions neither `MODULE_PATHNAME` nor `$libdir`
is treated as plain SQL. `VerifyExtensions` is the net under both guesses.

**Labels that changed alone.** A release can bump an extension's version without touching its SQL
(`pg_graphql` 1.6.2 to 1.6.3 ships `pg_graphql--1.6.3.sql` only: no install script of 1.6.2, no update
script). When the project's current release and the target both ship the install script of the two
versions, the two files are the same bytes and both controls name the same unversioned library, the
check accepts the extension, the plan says so, and after `VerifyExtensions` the upgrade sets
`pg_extension.extversion` to the new version in each database that has the old one (`followups.go`).
Nothing is dropped or recreated, so grants, comments and dependent objects stay. If the current
release's files are gone, nothing is proven and the strict check applies.

**Release migrations.** The Postgres artifact ships `share/supabase-cli/migrations/migrations`, which the
launcher runs only on an empty data directory. For existing projects an upgrade runs the files of the target
that `upgradeMigrations` names, whether or not the current release has them, as supabase_admin in the `postgres` database, each in a transaction,
after the new cluster is verified, and only the files named in `upgradeMigrations` (`followups.go`): each
was read and every statement in it can run twice. Any other file the target has and the current release lacks is left out and logged, so a
migration nobody reviewed never reaches a project's data. A failed step is the event
`project.upgrade_followups_failed` and a warning; the upgrade stands, because the cluster runs and its
extension code loads, and the next upgrade of the Postgres release tries again: the migrations run every time, and the
relabels that failed are kept in `upgrade-followups.json` in the project's state directory, which the extension check reads
the installed versions through (`throughPending`) until they succeed. 17.12.0.006 adds three such files: the PostgREST schema-reload event triggers, the
`search_path` pin on the extension helper functions (`grant_pg_graphql_access`, `grant_pg_cron_access`,
`grant_pg_net_access`, the watchers and the pg_graphql placeholder) and the same pin on `pgmq.drop_queue`.
The event triggers keep their names, so `internal/branching/schemadiff` still treats them as stock.

## Branches

`CreateRequest.Branch` (`*registry.BranchInfo`) makes the new project a branch from the moment it
exists (`internal/branching` builds on that). `DeleteWith` refuses (`ErrInvalidState`) while the project
has branches. `DeleteOptions.KeepRecord` removes the fleet tenants, route, units and data but keeps the
registry row and its sealed secrets, which ends `INIT_FAILED`; `CreateRequest.Recreate` builds a new
cluster over such a row. A branch reset uses the pair so that a failure after the old cluster is gone
leaves the branch registered instead of gone; it also sets `DeleteOptions.PurgeObjects`, which removes the
old cluster's Storage objects (the directory of the file backend, the `<ref>/` prefix of the S3 backend)
because the new cluster has none. A restore uses `KeepRecord` without it: it puts its own copy of the
objects back. A branch is created **homed on its parent's node** (`homeOfParent`; a project that is not a
branch starts where the leader is), so that the two databases are on one machine
(`internal/branching/README.md`, "Placement").

`CreateRequest.SettingsFrom` names the project whose saved settings the new one starts with: a branch takes its
parent's, before its units first start (`copyInitialSettings`, which skips a `Recreate`). The copy leaves out what
names the parent's host or sizes it, and the parent's credentials with the connections that go with them
(`projectconfig.BranchExcluded`, `BranchWithheld`). A create with no `Seed` also leaves out PostgREST's `db_schema`, because
the database starts empty and PostgREST would not start on a schema that does not exist yet. The
`project.settings_copied` event lists the withheld and deferred names, never a value. Whoever builds the schema then calls
`Engine.ExposeSchemasThatExist(ref, list)`: it keeps the names of the list that are schemas of the database now, saves them as
`db_schema` and restarts PostgREST once (`ApplyConfig`), and returns the names it left out. `SavedExposedSchemas` and
`SetExposedSchemas` read the saved list and put it aside or back without a restart; `internal/branching` uses them to start a
reset branch on the default schemas.

## Saved settings

`Settings` (implemented by `projectconfig.Manager`, set as `Node.Settings`) is read whenever units and
tenants are rendered: GoTrue's and PostgREST's environment (saved values laid over the base; an empty
value removes a variable), the cluster's server arguments (only the settings that overlap the class's
sizing; see `SplitPostgresSettings`), and the Storage and Realtime `TenantSpec`. A settings source that
cannot be read fails the render rather than falling back to defaults. The system project never reads
user settings.

A project's saved settings begin at its creation with the values of `projectconfig.NewProjectAuth`,
and a project created before them has no saved `mailer_otp_exp`, so its GoTrue runs on its own
default of 86400 as it always did. The schema default is not changed for that reason: it would
shorten the OTP of every existing project at its next restart.

`Engine.ApplyConfig(ref, service, opts)` (the `Reconfigurer` capability the Management API uses) makes a
saved change take effect and touches only what the service owns: GoTrue or PostgREST re-render and
restart (only the changed one); Realtime and Storage get `EnsureTenant`; Postgres gets `ALTER SYSTEM`
for settings not on the command line, a reset for those no longer saved, `pg_reload_conf`, and a restart
when asked and needed. A Postgres restart restarts the whole project like a pause and a resume (the
GoTrue and PostgREST units are bound to the cluster's). A paused project is not started, but its units
are rendered once from the saved settings, so a value a unit cannot carry fails the save and not the
resume. A project in a transitional status is refused (`ErrInvalidState`).

`ApplyOptions.Recover` is what the API sets on the apply that undoes a failed one. For Postgres, a
cluster that does not answer (a restart failed on a value Postgres accepted in `ALTER SYSTEM`) is
stopped, every setting of the schema is removed from `postgresql.auto.conf` offline, and the project
starts on the restored settings.

`Engine.SetDatabasePassword(ref, password)` sets the `postgres` role's password as a SCRAM verifier,
seals it, and refreshes the project's Supavisor tenant (which clears its pools and cached credentials).
It restores the old password if the registry write fails and only warns when the pooler cannot be
reached.

## Compute sizes

A project has a compute size, the way a hosted project has a compute add-on. `registry.Project.Class`
holds the size's name; `classes.go` is the table. Memory, vCPU count, connection limits, replication
limits and the pooler client limit are copied from hosted's published sizes
([compute and disk](https://supabase.com/docs/guides/platform/compute-and-disk)). Hosted documents none
of its generated Postgres settings, so those columns are ours, derived by the rules below.

| Size | CPU | MemoryMax | CPUQuota | max_connections | slots and WAL senders | pooler clients | pool size | shared_buffers | work_mem | max_worker_processes |
|---|---|---|---|---|---|---|---|---|---|---|
| `nano` | 1 vCPU shared | 512M | 100% | 60 | 5 | 200 | 20 | 128MB | 4MB | 16 |
| `micro` | 1 vCPU shared | 1G | 100% | 60 | 5 | 200 | 20 | 256MB | 4MB | 16 |
| `small` | 1 vCPU shared | 2G | 100% | 90 | 5 | 400 | 35 | 512MB | 5MB | 16 |
| `medium` | 2 vCPU shared | 4G | 200% | 120 | 5 | 600 | 45 | 1GB | 8MB | 16 |
| `large` | 2 vCPU dedicated | 8G | 200% | 160 | 8 | 800 | 60 | 2GB | 12MB | 16 |
| `xlarge` | 4 vCPU dedicated | 16G | 400% | 240 | 24 | 1000 | 95 | 4GB | 17MB | 16 |
| `2xlarge` | 8 vCPU dedicated | 32G | 800% | 380 | 80 | 1500 | 150 | 8GB | 21MB | 24 |
| `4xlarge` | 16 vCPU dedicated | 64G | 1600% | 480 | 80 | 3000 | 190 | 16GB | 34MB | 40 |
| `8xlarge` | 32 vCPU dedicated | 128G | 3200% | 490 | 80 | 6000 | 195 | 32GB | 64MB | 72 |
| `12xlarge` | 48 vCPU dedicated | 192G | 4800% | 500 | 80 | 9000 | 200 | 48GB | 64MB | 104 |
| `16xlarge` | 64 vCPU dedicated | 256G | 6400% | 500 | 80 | 12000 | 200 | 64GB | 64MB | 136 |

Derived settings (`newSize`):

- `shared_buffers` is 25% of the memory and `effective_cache_size` 75%.
- `work_mem` is the memory left after `shared_buffers`, divided by three times `max_connections`, from 4 MB to 64 MB.
- `maintenance_work_mem` is a sixteenth of the memory, from 32 MB to 2 GB; `max_wal_size` equals
  `shared_buffers`, from 128 MB to 8 GB.
- `max_worker_processes` is two per vCPU plus 8, never below 16 (pg_cron workers).
- The pool size of the project's Supavisor tenant is 40% of `max_connections`, rounded down to 5.
  `default_max_clients` is hosted's pooler client limit, held under `[fleet] pooler_max_client_conn`. A
  pool size or client limit that someone saved wins.
- CPU quota is 100% per core: 1 core for Nano to Small, 2 for Medium and Large, then the vCPU count.
- Memory and CPU become the project's `Limits` (systemd `MemoryMax` and `CPUQuota`) on each of its
  units. The cap bounds each unit, so a project whose GoTrue and PostgREST grew to the cap as well would
  hold up to three times its size; they use about 12 and 9 MB idle, and the capacity check counts one
  cap per project.

**Saved Postgres settings win**, as hosted's custom config wins over its generated one. A saved
`shared_buffers` stays when a project changes size, so a resize is refused when the saved Postgres or
pooler settings would not pass validation under the new size. `work_mem` is on the command line with the
other sizing settings, so a saved `work_mem` takes effect at the next restart.

**Names.** Studio's `infra_compute_size` values are the registry names above; the add-on variant (`addon_variant` in
the Management API) is `ci_<size>`, for example `ci_2xlarge`. `ParseSize` also takes hosted's titles (`XL`, `2XL`) and `default` (what a manifest
of an earlier version calls Micro). Sizes above 16XL are not offered.

**Node capacity.** A size is a cap, not a reservation, and an idle project uses a small part of it
(docs/reference/footprint.md: about 65 MB PSS, or 150 MB with page cache, against Micro's 1 GB), so the
node promises more memory than it has.

- `[compute] overcommit` (default 6, chosen so that the budget covers the idle projects docs/guide.md
  says a node holds: 48 Micro caps on 8 GiB, 96 on 16 GiB, 192 on 32 GiB) is the ratio: the memory caps
  of the projects that count may sum to the node's memory times the ratio. A size whose vCPUs exceed the
  node's cores is never offered.
- A create that names its size (`CreateRequest.Class`; a create without one gets Micro unchecked), a
  resize and a resume are refused with `*CapacityError` (400 through the API) when the node cannot
  honor them. Branch creates and restores as a new project always name their size, so they are judged
  like `--size`. A branch is judged against the node it will run on, its parent's (`capacityHome`; a recreated
  row keeps its own), so with `SetRemoteNodes` a branch of a project homed on a follower is judged on the
  follower's memory and not the leader's; the resources are asked for the parent, the only project of the
  family a peer knows before the branch's row exists. Going down never needs room.
- Projects that count: every one but the system project, a paused one (`INACTIVE`; it holds no room, so
  `Resume` judges its cap and cores like an upsize; the restart recovery of a daemon is not judged), a
  failed one and a removed one.
- `[compute] node_memory` and `node_cpus` override what is read from `/proc/meminfo` and the machine,
  for VMs whose view is the host's. Without `Engine.SetNode` (tests) nothing is checked.
- `supavise projects sizes` and the dashboard's size list use `Engine.Offers`, and `supavise status`
  shows the headroom.

**Resize** (`resize.go`; `Engine.BeginResize` and `Run`, or `Resize` for both):

1. Under the project's lock, taken without waiting (another operation running, in this process or
   another, is `ErrInvalidState`, 409 through the API): the project must be `ACTIVE_*` or paused. The
   saved Postgres and pooler settings are validated against the new size; one that does not fit refuses
   the resize with a 400 that names it (`*SettingsError`). The capacity check and the registry write are
   one step under a node-wide lock (the Engine's mutex and, with the Postgres registry, an advisory
   lock, so the daemon and the CLI cannot both take the last room).
2. The registry gets the new size and limits and the status `RESIZING` (`project.resize_started`).
   `BeginResize` returns here; the Management API runs `Run` in the background and the dashboard polls.
3. `Run` asks the shared services to let go of the database, stops the project's units, renders and
   starts them on the new size, waits for PostgreSQL, GoTrue and PostgREST to answer a real request, and
   updates the Supavisor tenant with the size's pool. Only this project restarts. The status returns to
   `ACTIVE_HEALTHY` and `project.resized` is recorded.
4. Any failure puts the previous size back: the record, the units and the tenant. The project stays
   `RESIZING` until the old units are back, then it is `ACTIVE_HEALTHY` on the old size and
   `project.resize_failed` carries the cause. Downsizing a project that holds more replication slots than
   the smaller size allows is the case that fails: Postgres refuses to start. If the old size does not
   come back either, the project is `ACTIVE_UNHEALTHY`.
5. A paused project only gets the new size in its record; `Resume` renders the units from it.

**Studio** changes the size with a `POST` of `{addon_type, addon_variant}` to `billing/addons` (routes in
`internal/api/README.md`), then sets `RESIZING` itself and polls. It adds a Nano card when the API lists
none and locks it on any plan but free unless the project is Nano already (supavise reports the plan
`enterprise`), so going down to Nano is a CLI or API step (`supavise projects resize <ref> --size nano`,
or removing the add-on). The cards have no disabled state, so sizes the node cannot give are left out of
the list; `supavise projects sizes` has them with the reason.

## System project

`InitSystem` is the same code path with ref `system` on `[ports] system_postgres` and
`system_gotrue`, class `system`, and no PostgREST. It creates the master key, starts the cluster,
creates databases `supavise`, `_supavisor`, `_realtime` and `_storage`, applies the registry migrations,
records the system project and its sealed credentials, and starts GoTrue for Studio sign-in
(`GOTRUE_SITE_URL` is `https://studio.<domain>`). Each of the last three databases belongs to its own
login role (`FleetRoles`: `supavise_supavisor`, `supavise_realtime`, `supavise_storage`), which owns the
database and the same-named schema, has no other access, and whose password is sealed in the registry
(`Engine.FleetCredentials`); fleet services connect with those, not as `supabase_admin`.
`supabase_storage_admin` may also use `_storage`.

`InitSystem` is idempotent. If the first-time init fails before the credentials are in the registry, it
deletes what it created. If the process dies mid-init, the next run notices (the launcher's init-pending
witness, or a cluster with no registry, no system credentials and no projects), removes that cluster and
starts over; a registry that holds projects but lost the system credentials is left alone and the error
says how to recover. `Open` connects to an initialized node for everything else; `RegistryDSN` is the DSN
other packages use to reach the registry.

**Dashboard SSO in the system GoTrue.** With `PlaneOptions.SystemAuth` (set by `Open` and `InitSystem`)
`supavise-gotrue@system` gets `GOTRUE_SAML_ENABLED=true` and a signing key of its own (the system secret
`saml_private_key`, created on first use), and its before-user-created hook points at the daemon's
loopback listener (`sso.HookURL`, signed with a secret derived from the master key).
`GOTRUE_DISABLE_SIGNUP` is `false` there, because GoTrue creates an SSO user by signing them up. Sign-up
stays closed because the hook refuses everything the daemon does not vouch for (`internal/api`, Single
sign-on), and GoTrue creates nobody while the daemon does not answer. Without `SystemAuth` (tests) sign-up
is closed. The daemon renders the unit again at every start and restarts it only when the files changed
(`RefreshSystemAuth`), so a node that is upgraded, or whose `[mail]` changed, picks the new environment
up without `supavise system init`.

Choices worth knowing:

- `wal_level` stays `logical` (the artifact's value): Realtime's `postgres_changes` needs it, and it is a
  superset of `replica`, so archiving and base backups are unaffected.
- `summarize_wal` is turned `off` after a primary starts, on Postgres 17.12.0.006 and later, where the artifact's
  template turns it on (hosted's default for PostgreSQL 17 and up). The summaries exist for incremental base
  backups, which Supavise does not take. With it on, a standby that is promoted waits for the WAL summarizer to
  reach the end of its WAL, and a replica seeded from a base backup has no summaries and no WAL before its start:
  the summarizer stuck at the first record and the promotion failed with "WAL summarization is not progressing"
  after 60 seconds (the two-servers failback on CI, where `pg_promote` then answered with an unexpected EOF). The
  setting goes through `ALTER SYSTEM` and a reload (`turnSummarizeWALOff`), not the unit's command line: a line in
  the unit would change the unit of every project that follows the node's pin, and an upgrade restarts no
  project. `postgresql.auto.conf` beats the template, goes with the cluster into a base backup and so reaches the
  standbys seeded from it. Releases before 17.12.0.006 run with it off already.
- `API_EXTERNAL_URL` is `https://<ref>.api.<domain>/auth/v1`, as hosted projects and the dockerless CLI
  set it. GoTrue resolves its mailer paths against that URL with an absolute path, which would drop
  `/auth/v1`, so `GOTRUE_MAILER_URLPATHS_{INVITE,CONFIRMATION,RECOVERY,EMAIL_CHANGE}` are set to
  `<API_EXTERNAL_URL>/verify`. Once the project has an active custom hostname, or else a vanity
  subdomain (`internal/domains`), the host is that one instead, which also moves the OAuth redirect URIs
  and the SAML endpoints, as on hosted. `GOTRUE_JWT_ISSUER`, `GOTRUE_SITE_URL` and PostgREST's OpenAPI
  URI keep the derived values, so adding or removing a domain invalidates no session.
- `GOTRUE_MAILER_AUTOCONFIRM=true` until SMTP is configured; nobody could confirm an address otherwise.
- `DataSeeder` fills `<project>/postgres/data`; `postmaster.opts` is created if missing because
  `pg_basebackup` omits it and the launcher refuses a data directory without it.
- Unix socket paths are limited to about 100 bytes, so on macOS and in tests the state directory must be
  short; the plane refuses a longer one with a clear error.

## Replicas

A replica is the project's Postgres in standby mode plus its own PostgREST, on a node that is not the
project's home (design 2.7). It uses the units `supavise-postgres@<ref>` and `supavise-postgrest@<ref>` of
its node, so no unit template differs from a primary's; a node is either a project's home or holds its
replica, never both. The role decides the ports and the settings when the units are rendered
(`replica.go`, `replica_promote.go`, `cluster_sql.go`). A primary's units are rendered exactly as before:
`TestPrimaryUnitsMatchV011` compares them with golden files the v0.1.1 sources produced
(`testdata/v0.1.1`), so an upgrade restarts no project.

| | Primary | Replica |
|---|---|---|
| Postgres port | `config.PortsFor` (`project_base + 3*seq`) | `config.ReplicaPorts` (`replica_base + 3*seq`); the system cluster's standby takes `replica_base` itself |
| Postgres settings | the class's and the saved ones | the same, plus `hot_standby=on` and `hot_standby_feedback=on`; `archive_mode=on` (a standby never archives) |
| PostgREST port | `project_base + 3*seq + 2` | `replica_base + 3*seq + 2` |
| `PGRST_DB_URI` | the primary on its canonical port | `postgres://authenticator:...@127.0.0.1:<replica>,127.0.0.1:<canonical>/postgres?target_session_attrs=read-only`: the pool uses the replica; only the `LISTEN` session reaches the primary, through the canonical port, which is a forwarder to the home on another node |
| JWT secrets, saved PostgREST settings | the project's | the same, so one apikey works on every database |
| GoTrue | yes | no |

`PostgresPlane` operations (all take a `ReplicaTarget`: identifier, project row, keys):

- `CreateReplica`: directories, `pg_hba.conf` and the pgsodium root key, the seeder (`ReplicaSeeder`,
  the backup service's `SeedReplica`; it receives the canonical Postgres port and the replication
  password, or no upstream for an archive-only standby), `postmaster.opts`, then the cluster, waiting
  until it accepts connections. A failed seed removes the partly extracted directory, so the call can
  be repeated. `ErrClusterExists` when the directory holds a cluster. `ReplicaCreateOptions.Progress`
  reports the stages the node agent turns into setup steps.
- `StartReplicaDatabase`, `StartReplicaAPI`, `StartReplica`, `StopReplica`, `RemoveReplica`,
  `ReplicaHealth` (cluster and PostgREST; a replica has no GoTrue) and `ObserveReplica` (role,
  receiver status, LSNs and lag as Studio computes it: 0 when everything received is replayed and
  the receiver streams, else the time since the last replayed commit).
- `PromoteReplica` (step 4 of a project switchover): waits for replay to reach `WaitLSN` (the record that
  starts there must be replayed, and everything received: `FinalCheckpoint` gives the start of the
  old primary's shutdown checkpoint, its last record), optionally lets `restore_command` drain the archive
  (replay must stand still for one `wal_retrieve_retry_interval`, at most 10 seconds), writes
  `promote.ok` with the epoch (the content `backup.FormatPromoteOK` writes, which lets the WAL relay
  accept the first push; a standby that does not promote carries none), runs `pg_promote` and a
  checkpoint, stops the units, removes the recovery settings (`hot_standby` and the header of the
  backup service's block among them) from `postgresql.auto.conf` and `standby.signal`, and starts the
  cluster from the primary's spec on the canonical port. GoTrue and PostgREST start with `Start` once the
  registry names the node the home. A repeat after a failure at any point finishes the job; a cluster
  that already runs as a primary on its canonical port is left alone.
- `DemoteToReplica` (step 7): for a cluster that shut down cleanly (`ReadControl` reads `pg_control`, so
  no binary is needed; `ErrNotCleanShutdown` otherwise): removes `promote.ok` and the GoTrue unit, writes
  `primary_conninfo` (the canonical port, a forwarder to the new home), `restore_command`
  (`PlaneOptions.RestoreCommandFor`) and `recovery_target_timeline = 'latest'`, creates
  `standby.signal` and starts the replica's units. The old timeline ends at the shutdown checkpoint
  where the new primary's begins, so no base backup is read. A repeat after the standby it started
  stopped or crashed starts it again without the shutdown check, which only a primary has to pass.
- The ports. On the node of a replica the canonical ports are forwarders to the project's home, and on
  a project's old home the replica ports may be forwarders to another replica. `PromoteReplica` and
  `DemoteToReplica` take the project's ports from the forwarders before they start Postgres on one
  (`PlaneOptions.HoldPorts`, `SetPortHolder`; the daemon binds it to `mesh.Forwarders.Suspend`). A
  promotion does so once the standby is promoted, so a promotion that stops earlier leaves the standby's
  stream through the forwarder alone. A demotion gives them back when it returns; the hold covers every
  forwarder of the project, the canonical Postgres one the standby streams through included, so the
  demoted cluster catches up from the archive meanwhile and streams once the call has returned. A
  promotion keeps them until `Start` of the project succeeds on the node, which is after the registry
  names the node the home, and gives them back at once when it fails. `Start` of a project with no hold
  does nothing more than before.
- `ReloadSchema` and `RunSchemaReload` send `SIGUSR1` to the replica's PostgREST every
  `[replicas] schema_reload_seconds` (default 10): the NOTIFY alone can arrive before the WAL of the
  change was replayed (spike S3). A PostgREST that started less than 5 seconds ago is left alone, because
  `SIGUSR1` ends a process that has not installed its handler yet.

The settings of a cluster in recovery are written and removed by one set of helpers (`standbyconf.go`):
`ConfString` and `KVQuote` quote the values, `ClearStandbyBlock` removes every recovery setting and the
header of the block the backup service's seeder appends (with `archive`, the archive settings of that
block too, so that a cycle of demotion and promotion does not add a pair of them each time).
`internal/backup` imports them; there is no second copy of the quoting. The seeder keeps a marker file
(`SeedMarker`) in the data directory while it fills it: nothing starts a unit on a directory that carries
it (`replicaPostgresSpec`, `DemoteToReplica`), because a seed that was cut off holds a `backup_label` and
no `standby.signal` and would come up as a primary. A standby that starts removes a `promote.ok` an
aborted promotion left, since the relay trusts that file for the epoch it names.

A server that joins a cluster builds its standby of the system cluster before its daemon runs
(`SeedSystemStandby`, `SystemStandbyPreflight`; `placement.SystemStandby` adapts them to the join's
`SeedFunc` and `Preflight`). `OpenStandbyPlane` builds the plane for it over the supervisor and the artifact
store, with an in-memory registry that is never read. `SystemStandbyPreflight` wants a backend a second
server can read (not `file://`), room on the disk and the Postgres release on disk;
`SystemStandbyJoinPreflight` is the same without the backend, for a server that has not joined yet, because the
leader's `[backup]` replaces its own with the join (the AWS joiner passes no `--s3` flags). The plane renders the replica's spec for the system project from this
node's pins, with credentials of its own for the pgsodium root key (nothing in the system cluster is
encrypted with it; the node agent renders the registry's key over it once the registry can be read)
and the leader's replication password. It can be repeated: a directory with the seeder's marker is
started over, a standby of the same identifier that was built and did not start is started, and any
other data is refused with `ErrClusterExists` and left untouched.

`pg_cron` and `pg_net` need no setting: their workers do not start on a standby and start at the
promotion without a restart (spike S2). `ClusterSQL` (`PlaneOptions.ClusterSQL`) is the seam for the SQL
these operations run, so that the state machines are tested with a fake runner.

### The Engine in a cluster

`Options.NodeID` is the node the Engine runs on. `StartActive`, `Recover` and `SettleUpgrades` leave a
project homed on another node (`registry.Project.NodeID`) to its home (`EnsureTenants` registers every
project on a writable Engine, because the shared services run on the leader), and the
Engine of a follower (`OpenOptions.ReadOnly`: the registry opens with `registry.OpenReadOnly` through the
system standby's socket on the replica port, `FollowerRegistryDSN`) takes no advisory locks and settles
nothing. `Open` looks the node id up (`SelfNode`: the node named `[node] name`, else the founder on a
writable registry).

A project homed on another node is driven only by an Engine whose plane is a `HomeRouter`
(`internal/placement`'s `Router`), and only through the operations whose every step is a plane call, a
registry write or a call on the shared services: pause, resume, delete (but see the final backup below),
key rotation, settings, password change, resize and health. Anywhere else they answer `ErrInvalidState` naming the home, because this node's plane would act
on whatever it holds of the project, which is a replica, and `Health` would report the replica's units
as the project's. `Engine.SetPlane` puts the router in front of the node's plane; the router has every
optional capability the Engine finds by type assertion (`FullPlane`), and answers `ErrNotSupported` to
the ones that apply settings on the node itself. The rest of what such an operation does follows the home
through two more seams that `internal/app` sets beside it:

- `SetTimers`: the nightly base backup timer starts and stops on the node that is the project's home,
  where its data is, and not on the leader. `Engine.Timers` is the node's own, which the daemon provides
  as `lifecycle.Timers` to whoever starts or stops a primary on this node (the failover). A follower
  (`OpenOptions.ReadOnly`) has no timers to start: `supavise backups create` writes the registry,
  which its copy does not take, so its `StartTimer` stops the timer (one left from when the node led)
  and the leader takes the nightly backup of the projects homed on it (`placement.ScheduledBackups`).
- `SetRemoteNodes` (`NodeResourcer`): a resume, a resize, the create of a branch and `Offers` are judged against the memory and
  cores of the home, read on that node, with the registry's projects and replicas for it and the leader's
  `[compute] overcommit`. Without it a project homed elsewhere is not judged.

What reads or writes this node's own disk, backup service or artifacts is refused for a project homed on
another node whatever the plane: restore and upgrade (the upgrade runs on the home: see
`BlockerElsewhere`). The final backup of a delete is taken on the home when `SetRemoteBackups` gives
the Engine a `RemoteBackups` (`internal/placement`'s `RoutedBackups`: the Storage objects and Edge Functions
are snapshotted here, where the shared services keep them, and the base backup is taken on the home and
recorded here); without it that delete is refused as well, and `SkipFinalBackup` deletes without one.

Three more seams belong to the cluster. `SetPeerRefresher` (`fleet.PeerRefresher`): after the Engine
refreshes a tenant in this node's Supavisor (a database password, a restore, `EnsureTenant`) it asks the
other nodes that run Supavisor to drop their copy, and an unreachable one costs a warning.
`EnsureTenant(ref)`, `QuiesceTenant(ref)` and `Lock(ref)` are the failover orchestrator's `Fleet` and
`Locker`: register a project and its replicas again once its database answers at the home it moved to,
let the shared services go of its database before a planned stop (the error is returned, unlike a pause's
quiesce), and hold the project's operation lock for the steps of a move. Only `Lock` takes the lock:
the orchestrator holds it while it calls the other two, and the lock is not reentrant. The daemon's
sweep (`EnsureTenants`) holds no lock of its own and takes one project's lock at a time.

A primary that a peer replaced is not rendered or started: `fencedErr` reads the fence records of the
node and of the project (`internal/failover/fenced`) in `postgresSpecFor` for a primary, `apiSpecs`,
`startRendered`, `PromoteReplica` and `Engine.startOne`, so boot, a
resume, a settings restart, an upgrade's rollback and the Engine's other restarts all answer
`ErrFenced` and write no launcher. A record that cannot be read blocks too. A replica is not a
primary and starts on a fenced node (it is how the node is rebuilt), so `DemoteToReplica` and the
replica starts do not check the fence. `PromoteReplica` checks first, so `ErrFenced` from it is a
refusal that changed nothing. A record that appears after `pg_promote` ran is caught by the check in
`StartDatabase`, which ends the promotion; that error says the cluster was promoted and its primary did
not start, and it does not wrap `ErrFenced`, so `placement.Refused` does not read it as a refusal. `Engine.PendingRestart` and `Engine.RestartPending` answer no for a
fenced primary instead of the error: it does not run here, so no restart is owed, and
`supavise upgrade` goes on to the next project.

- `Capacity` counts the replicas on the node with their project's memory cap (`ComputeNodeCapacity`);
  a failed or going-down replica and the system standby count nothing. The replica of a paused project
  counts: pausing stops the project's own units, and its replicas keep their memory.
  `AdmitReplica` is the check a node runs before it takes a replica: room in the budget and on the
  disk (the base backup's size plus a quarter and 1 GiB).
- Resize: a larger size restarts the replicas first, a smaller one last (`ReplicaFleet`,
  `Options.Replicas`). The replicas of a project restart together, four at a time, and each has a
  deadline (`Options.ReplicaRestartTimeout`, five minutes), so a node that does not answer holds the
  resize or the save of a setting for that long and no longer. A replica that does not come back is
  `ACTIVE_UNHEALTHY`, leaves the event `replica.resize_failed` and is reported through
  `ReplicaFleet.Failed`; it does not stop the primary. A caller that gives up (a stopped daemon) leaves
  the replica's status as it was and raises nothing. A grow whose primary fails puts the replicas back on
  the old size.
- Keys: `RotateKeys` and `SetJWTSecret` restart the PostgREST of every running replica after the primary
  and the fleet tenants took the keys (`updateReplicaKeys`, `ReplicaFleet.RestartAPI`, the peer action
  `restart_api`). A replica's PostgREST holds the JWT secret it was rendered with, so without this the replica
  endpoint and the load balancer (`<ref>-lb` sends reads to the replicas) refuse the new keys and keep
  accepting JWTs signed with the previous secret. Each node renders the unit again from its copy of the
  registry and restarts it when the rendering changed; the standby's Postgres keeps running. The leader sends
  `secrets.ProjectKeys.JWTDigest`, and a node whose copy still holds other keys (the copy is a hot standby
  of the leader's system cluster) reads again for `AgentOptions.KeysWait` (20 seconds) and then refuses with
  `placement.ErrKeysBehind`, so a lagging copy never renders the previous secret as if it were the new one.
  The replicas update together, four at a time, each under a deadline (`Options.ReplicaRestartTimeout`, two
  minutes for this call when it is zero). The primary goes first, so a change that is taken back never reached
  a replica. A replica that does not answer, or whose PostgREST does not come back, is named in a
  `*ReplicaKeysError` after the others finished, leaves the event `replica.keys_failed`, and does not take
  the change back: that would restore the replaced secret, often a leaked one, on the primary and on every
  replica that took the new one. A replica that is being set up or removed is skipped, because it reads the
  keys when it starts. The replicas of a paused project that run are updated too: they keep running, and
  `Resume` renders only the primary. The retry is `SetJWTSecret` with the secret the project has (Studio's
  form with the same secret): it restarts nothing on the primary and renders each replica's unit again, which
  restarts only the ones that were behind. A process with no `ReplicaFleet` (the command line) cannot reach
  the nodes: `rotate-keys` prints the keys and then names the running replicas it could not update. Realtime
  and Storage have one tenant per project on the leader and none per replica, and Supavisor's replica
  tenants carry no JWT secret, so there is nothing else to update. The proxy on each node drops its cached
  keys when the registry says they changed (a follower's registry polls once a second).
- Restarting a project restarts its primary only: the Management API restarts with a pause and a
  resume, and neither touches the replicas, which keep their rows, their units and their stream from
  the archive while the primary is down (a test pins it).
- Postgres settings: a save that restarts the primary (`ApplyOptions.RestartDatabase`, with a setting
  that waits for a restart) restarts the replicas after it. A standby pauses replay when its
  `max_connections`, `max_worker_processes`, `max_wal_senders`, `max_prepared_transactions` or
  `max_locks_per_transaction` is below the primary's, and resumes when it restarts on the new values.
  The replicas restart after the primary whichever way the value moved, so a raise leaves a replica
  paused for the seconds the restart takes. A replica that does not come back is `ACTIVE_UNHEALTHY`,
  leaves the event `replica.restart_failed` and is reported through `ReplicaFleet.Failed`. A save that
  leaves the restart to the user restarts no replica, and neither does the restart that applies it later.

## JWT signing keys

`signing_keys.go` is `SigningKeyManager`: migrate the legacy secret, create (generated or imported), move (rotate is standby to in_use), delete, and add a verify-only public key. Each call takes the project's lock, loads the keys, asks `secrets.SigningSet` for a plan, and applies it: the registry, PostgREST (`SigningPlane.ReloadVerifiers`: the key file is rewritten and PostgREST gets `SIGUSR2`, or restarts when its unit changed), the Realtime and Storage tenants, GoTrue (`ReloadSigner`: its config directory is rewritten and it gets `SIGUSR1`, or restarts when its launcher changed), a probe of each service (`ProbeJWT`), and then the replicas. A step that fails puts the previous keys back (`*SigningKeysError`). A plane that is not a `SigningPlane`, or that answers `ErrNotSupported`, is driven with `Reconfigure`. Refusals are `*SigningKeyConflict` (409), `*SigningKeyInvalid` (400), `ErrSigningKeyNotFound` and `*SigningKeyThrottled` (429, with the text Studio parses).

A project renders in the legacy way, byte for byte, while `SigningSet.NeedsKeySet` is false: legacy mode, and a migrated project whose key in use is still the legacy secret. `AutoMigrateSigningKeys` (the daemon calls it at start) migrates every legacy project of the node by writing the registry only. `Create` starts a project with an asymmetric key in use (`CreateRequest.Signing`, else `[projects] default_signing_keys`). `RotateKeys` and `SetJWTSecret` refuse a project whose services verify with a key set. See docs/design.md section 14.

## Tests

The `test` job of the `ci` workflow runs `go test ./internal/lifecycle/` against fakes. The replica
operations run against a fake supervisor and a fake `ClusterSQL`; the linux job `replica-blocks` runs
them on real clusters (`internal/placement`, `TestIntegrationReplicaBlocks`). The integration
tests (`go test -run Integration -v ./internal/lifecycle/`) run the create, health, SQL, pause, resume,
rotate, delete cycle against real artifacts with the exec backend. They need unpacked slim-services
artifacts (`postgres-17*`, `auth-*`, `postgrest-*`) in the directory `SUPAVISE_TEST_UNPACKED` names
(default `~/.cache/sbctl/unpacked`). The linux jobs `systemd-smoke`, `compute-smoke`, `settings-smoke`
and `upgrade-smoke` run the systemd, compute size, saved settings and upgrade flows.

## Limits

- `Recover` does not finish an interrupted restore (`RESTORING`): the project stays `RESTORING`, the data
  directory the restore moved aside is `<dir>.pre-restore-<time>`, and an operator decides
  (`internal/backup/README.md`, "Restore"). A delete interrupted by a version that recorded no events
  (`GOING_DOWN` with no `project.delete_started`) is only logged.
- `pg_hba.conf` is rewritten on start but a changed file is not reloaded in a running cluster.
- Fleet tenant calls are a hook (`Options.Fleet`).
- Upgrades across Postgres major versions (`pg_upgrade`): the eligibility answer says there is no upgrade
  path. Upgrades never touch the shared services (Supavisor, Realtime, Storage, pgmeta, Studio, the edge
  runtime); they move with the node.
- `Usage` reports disk bytes and unit memory only.
- A major upgrade of a project that has replicas is refused (`has_replicas`); there is no option that
  drops the replicas first, and a bump of the Postgres artifact has no replicas-first order: the manifest
  has no `wal_compat` field to say when one is needed.
- Replicas follow the primary's size and settings only through the restarts above. A resize, or a save of
  Postgres settings, made while the project is paused, and the restart that applies a held-back setting
  (`RestartPending`), restart no replica. A standby whose limits are below the primary's pauses replay
  until it restarts, so restart the replica after such a change.
- Restore and upgrade are refused for a project homed on another node: the Engine works on this node's
  disk, and a restore drives the Manager of the node that holds the data. They run once the project is
  homed here again (an upgrade, on its home with `supavise upgrade`).
- A project homed on another node answers `ErrNotSupported` to the optional capabilities (Postgres
  settings, role passwords, extensions, render checks); they are applied on its home. The settings of
  GoTrue and PostgREST reach it as a `Reconfigure`, which restarts both. Create with a `DataSeeder` runs
  on the node that is the home.
- The move of a project between nodes has a window between the planned stop of the old primary and the
  move of the home in the registry: a daemon restart in it starts the old primary again at boot, because
  the registry still names the node the home, until the fence record the orchestrator writes after the
  promotion. `localPrimaries.Stop` (`internal/app/wire_primaries.go`) leaves no hold of its own.
- A replica is not stopped, started or removed with its project (pause, resume, delete): the replica
  controller does that through the node agent.

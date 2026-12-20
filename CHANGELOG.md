# Changelog

All notable changes to this project are documented here. The format is loosely
based on [Keep a Changelog](https://keepachangelog.com/), and the project aims
to follow semantic versioning.

## [Unreleased]

### Added

- **Runner: filehost credentials for deploy downloads.** `FilehostUsername` and
  `FilehostPassword` in the runner config are sent as HTTP Basic Auth on the
  GET `getlib` uses to fetch a deploy project, so a filehost configured with
  `AnonymousAccess = "none"` can serve deploys instead of answering 401. An
  empty username keeps the previous behaviour exactly — an anonymous download,
  which is what an open read policy expects — and the client comes from
  `client.HTTPClientFor`, so the runner inherits the same connection pooling,
  the `ResponseHeaderTimeout` that bounds a half-dead filehost, and the
  environment's proxy settings as every other tie client. A fleet join
  propagates both keys to the new host (`buildHostConfig`), because it
  downloads from the same filehost; without them a joined host registers and
  then fails every deploy. The config echo fixture and its pinned key set grow
  by the two keys. Scope note: this covers the runner's own downloads. Job
  containers reach the filehost through the frozen CLI contract
  (`-filehost`, `-inputhash`, …), which carries no credentials, so a job that
  uploads still needs an open write policy.

- **`tieaudio`: the audio engine, absorbed from the pwplay repository.** The
  player engine, the HTTP client and the PipeWire backend that used to live in
  their own module are now `tieaudio/player`, `tieaudio/client` and
  `tieaudio/pipewire` here, and the three programs that used to build from it
  are `cmd/tie-audio-server` (the HTTP-controlled player that runs next to a
  tie server and serves the queue, transport and play history),
  `cmd/tie-audio-client` (an interactive terminal client) and
  `cmd/tie-audio-player` (a standalone local player). The engine is what
  tie-audio drives for on-device playback, so folding it in lets the GUI and
  the engine evolve and ship together; the demo programs move to
  `tieaudio/examples/<name>/`, one `main` per directory, so `go build ./...`
  and the test sweep cover them.

- **`tieaudio`: stream and cache on-device playback; a buffering state.** The
  player's cache hooks let an embedder keep a persistent, size-capped on-device
  cache of stream blobs. `CachePath` resolves a cache hit to a local path — or,
  when pre-fetching the next track, downloads a miss in full so gapless playback
  stays seamless. `CacheStream` tee's a live HTTP response body into the cache,
  so a track that is not cached yet plays as soon as its first seconds arrive
  instead of after a whole-file download; the blob is stored once and verified,
  and an abandoned stream leaves nothing behind. `Player.IsBuffering` — surfaced
  on the server's `/status` and the client's `Status` — reports playback that is
  running while the ring holds too little audio to play smoothly, so a UI can
  show a loading state instead of claiming sound has started. The cache itself
  (a content-addressed blob store with least-recently-used eviction) lives in
  tie-audio, which implements both hooks.

### Fixed

- **`tie upload` reports a refused write instead of printing an empty hash.**
  A filehost can refuse an upload — a read-only account, a full store — and can
  drop a blob whose recomputed checksum disagrees with the client's (422). Both
  arrive as an item carrying its own `ErrorMsg` and an empty hash rather than as
  a transport error, which is why `UploadToWithOptions` documents that callers
  must check each item's `ErrorMsg`. The command checked only the aggregate
  `ErrorMsg`, and only when there were no items at all, so a refusal printed a
  row with an empty hash beside the filename and **exited 0**: a script read a
  refusal as a result. Items that failed are now collected, the rows that did
  succeed are still printed (an upload is not transactional), and the command
  exits non-zero naming what failed. `tie import` already checked the aggregate
  and was unaffected. Closes #206.

- **Online playback reports a refused download instead of failing to decode.**
  The HTTP fetch behind URL playback (`downloadToTempFile`) checked only the
  transport, never the response status, so a 401, 403, 404 or 5xx from the
  filehost had its (often empty) error body written to the temp file and the
  decoder then failed on it with an opaque "failed to decode FLAC" — the
  failure mode a locked-down filehost's refusal used to present. Non-2xx
  answers now fail immediately as `filehost returned <status> for <url>`.

## [0.13.0] - 2026-12-18

### Added

- **`runscript`: Risor v3 scripting for runner clients.** A script uploads
  inputs, runs jobs, chains their outputs, selects parts of earlier outputs
  as new inputs, declares pipelines and downloads results, as a small typed
  [Risor v3](https://github.com/deepnoodle-ai/risor) program. `tie-run run.tie`
  runs one; `tie-run new-script <image>` writes a starter. Every failing step
  raises, so a script stops at the first failure and exits 1 (a failure
  recovered with `try` still exits 1); mistakes such as a misspelled method are
  reported before anything is uploaded. A distribution names the script
  global, file extension, default runner and environment variables with a
  `runscript.Brand` and calls `runscript.RunFile`. See docs/scripting.md.
  Depends on the `core3` headless runtime of fynerisor v0.21.


- **Filehost: a store can spread over several disks (ADR 0003).** A
  `[[BlobPaths]]` entry may list `[[BlobPaths.Branches]]` (`Path`, `ID`,
  `Mode` = `rw`/`nc`/`ro`, `MinFreeSpace`) with a `Policy` (`pfrd`, the
  default, places at random weighted by each disk's free fraction; `mfs` the
  most free bytes; `ff` fills disks in order). Each disk is an independent
  filesystem carrying its blobs *and their records*, so losing one loses
  exactly what was on it. A full store answers **507**. Lookups, `/-/has`,
  `/-/keys`, dedup and the reaper search every disk. The single-`Path` form is
  unchanged. See `docs/filehost-admin.md`.
- **`tie-filehost init-branch -store NAME PATH`** writes a disk's
  `.tie-branch` identity and prints the config entry; the ID must be in the
  config, and a configured disk without its identity file (an unmounted
  mount point) is **offline** — never written, and the reaper pauses until it
  is back. The server never initializes a disk itself.
- **`tie-filehost drain`** empties an `nc` disk onto the store's others,
  re-verifying every blob on the way, safe while the filehost serves; the
  procedure for retiring a disk is in `docs/filehost-admin.md`.
- **Filehost scrub.** With `ScrubInterval` set the filehost re-reads every
  blob at a capped rate (`ScrubBandwidthMB`, default 20 MB/s), resumes across
  restarts, and moves a blob whose bytes no longer match its address to
  `.quarantine/` on its disk, where it reads as missing. Heal with
  `tie sync-blobs --from <backup> --to <primary>`. While a quarantined
  directory manifest is unhealed the reaper does not sweep. Off by default.
- **`GET /-/admin/stats`** (read-only) reports stores, disks (mode, online,
  space, approximate blob counts, scrub progress, quarantine), the reaper's
  last pass and what holds it, and the read cache. **`tie filehost status`**
  prints it per disk and exits 1 when a disk is offline, blobs are
  quarantined, or the reaper is held — cron-able.
- **`admin` role** (`Role = "admin"`), above `write`. Needed for
  `/-/admin/`; `AnonymousAccess` refuses `"admin"`. `tie-smb` treats it as a
  writer (it compared roles with `==`).
- **Triplestore `GET /-/admin/stats`** (admin role): per loaded collection
  its interned entries, record-file size, live records and free slots (or the
  exact triple count in memory mode), write-queue backlog, triple cache and
  search-cache use, and any sticky I/O error; plus request concurrency. Read
  from counters the engine already keeps — no I/O, no index walk
  (`tiedb.TieTree.CollectionStats`).
- **tie-smb status endpoint** (`StatusListen`, off by default):
  `GET /-/version` and `GET /-/admin/stats` (admin role) report the share,
  users, targets, blob cache, pending and spooled writes.
- **A `process` block in every admin stats reply** (filehost, triplestore,
  tie-smb): build, start time, uptime, goroutines and Go memory
  (`internal/procstats`; `fhclient.ProcessStats`).
- **Scheduled backup, systemd and OpenRC** (`contrib/backup/tie-blobsync.sh`,
  `contrib/systemd/tie-blobsync.{service,timer}`,
  `contrib/openrc/tie-blobsync`): the backup host pulls from the primary with
  `tie sync-blobs` on a timer, a supervised loop, or cron, configured in
  `/etc/tie/blobsync.conf`. Installed by `contrib/install.sh`, enabled nowhere.

### Changed

- **On-disk format: the filehost's retention index is now an append-only
  log.** `.tie-retention.json` (one file per store, rewritten in full on every
  upload that carried a retention) is replaced by `.tie-retention.log` on each
  disk: one JSON object per line (`{"h","o","e","u"}`, or `{"h","d":true}` to
  forget), last line wins, compacted at start-up and after each reaper sweep.
  An existing `.tie-retention.json` is folded into the log on first start and
  renamed to `.tie-retention.json.migrated`. A downgraded filehost would see no
  retention (every blob permanent — nothing deleted early); rename the
  `.migrated` file back to undo. The directory-manifest index likewise lives
  on the disk holding the manifests.
- **`tie sync-blobs` no longer stops at a bad blob.** A source blob whose
  bytes no longer match their address (refused by the target with 422, so rot
  never reaches a backup) or that the source reaped mid-run is skipped and
  named on stderr; the rest of the run lands and the command exits **1**
  instead of 4. `synclib.Summary.Failed` lists them; `Sync` returns an error
  wrapping `synclib.ErrIncomplete` and the first cause
  (`fhclient.ErrChecksumMismatch` is new, wrapped by `PutContext` on a 422).

- **`GET /-/version` asks for credentials, not just the read role.** Both
  servers gated the endpoint at `AccessRead`, which is consistent until a
  filehost is configured with `AnonymousAccess = "read"` — then the read
  policy is open to the whole internet (as it must be, for a runner that
  downloads projects without credentials), and the build string went public
  with it. `auth.Store.RequireAuthenticated` now guards the endpoint: valid
  credentials for a configured account, or no gate at all on an instance with
  no accounts (an open local server stays probeable). `triplestore` is
  unchanged in behaviour; `filehost.uid.bz` now answers 401 like its sibling.

### Fixed

- **Runner proxy: a service that knows its own mount is not prefixed twice.**
  A backend configured with its external path — a git forge's
  `EXTERNAL_URL`, a Hugo site built with a `baseURL` under
  `/service/{name}` — emits redirects and
  attributes that already carry the prefix. The proxy strips the prefix on the
  way in and added it again on the way out, so a login on such a service
  landed on `/service/{name}/service/{name}/…`, a 404, even though the session
  had been created. `rewriteToExternal` now treats the prefix as idempotent
  (and strips it in clean-URLs mode, where the hostname carries no prefix), and
  the body collapse pass no longer requires a trailing slash after the doubled
  prefix — an attribute like `data-suburl="/service/x"` ends at a quote.
- **Runner: a webservice keeps its operator port pin across a re-deploy.**
  `ServiceExternalPort` is normally dynamic for `WebserviceV1`, but an
  operator can pin one in the runner config so the reverse proxy has a
  stable upstream. A re-deploy rebuilt the entry from the request and
  dropped the pin to 0, moving the service to a pool port and breaking the
  proxy rule that addressed it. The pin now survives, like the other
  operator settings.

### Added

- **Runner: `ServiceExtraPorts` publishes a service's additional container
  ports 1:1.** `ServiceExternalPort` is one port, which is not enough for a
  service that speaks several protocols — a git forge answers HTTP on its
  internal port and git-over-SSH on 2222, and the second one had no way out
  of the container. The operator lists the extra ports in the runner's own config
  (`ServiceExtraPorts = [2222]`); each becomes a `-p N:N` mapping, is
  reserved from the dynamic pool at restore and start, and is kept across
  stop/start cycles like any other pin. They are operator settings: a
  re-deploy preserves them, and fleet replication drops them, because host
  ports belong to the host running the service.

### Dependencies

- All modules updated to their latest versions (urfave/cli v3.15, uidbz/conf
  v1.2, x/net v0.65 and its siblings, ...); the build requires Go 1.27.5, which
  clears the standard-library advisories `govulncheck` reported on 1.27.4.

## [0.12.0] - 2026-12-04

### Added

- **`tie sync-blobs`: one-shot blob replication between two filehosts
  (ADR-0001 P1, blob half).** It pages the source store's key list
  (`GET /-/keys`), asks the target which keys it already holds (`POST /-/has`
  in `--batch`-sized groups), and pushes only the set difference through the
  ordinary `PUT /upload/{hash}` path in ascending hash order, carrying each
  blob's retention over explicitly (`GET /retention/{hash}` on the source ->
  the upload's `Tie-Retention` on the target, so permanent blobs stay
  permanent and a target store's `DefaultRetention` cannot stamp replicated
  data). `--dry-run` reports the planned pushes and bytes without moving
  anything; `--all` syncs several stores pairwise by name; the run prints one
  summary line per store (scanned/missing/pushed/bytes). The new `GET /-/keys`
  spelling (no store name = the default store, mirroring `/-/has`) closes the
  gap where the `{store}` wildcard could not address the default store. The
  reaper half of P1 and cross-site retention policy remain open questions of
  the ADR.
- **`io/fhclient` gained `Client.Retention`** (the `GET /retention/{hash}`
  answer) and `io/synclib` carries the replication diff/push loop; both are
  what `tie sync-blobs` runs on.

### Fixed

- **Cancel during container launch could miss the launch entirely.** The
  launch context's cancel was registered only after admission completed
  (store write, OnStart, log sink), so a cancel landing in that window found
  a running job with no cancel reachable: `Cancel` returned "no such
  container" while the container kept coming up. The cancel is now
  registered in `tryAdmitLocked` under the same lock that publishes the
  running entry, and dropped with it — `Cancel` always finds both maps or
  neither.
- **`SetResult` markers (and job results) lost under load.** `Cmd.Wait()`
  closes the stdout/stderr pipe read ends when the process exits, racing the
  scanner goroutines mid-read; the container's final lines — exactly where
  images emit `SetResult` — were dropped silently. Both scanners are now
  drained before `Wait`.
- Deterministic port claiming and finish-marker synchronization in the
  `runner/service` and `runner/scheduler` tests; these were the flaky CI
  reds on untouched packages.

## [0.11.3] - 2026-11-30

### Added

- **Runner config key `RetentionDays`: the runner now enforces its own history
  window.** `Store.ReapRetention` existed but had no caller, so a runner's job
  and pipeline history only ever grew. The scheduler sweeps the store once a day
  from its cleanup loop (`scheduler.ReapHistory`), and a reaped job's spilled log
  file is removed with its record. Records still queued or running are not
  history and survive any window however old they are — deleting the record of
  live work strands it: an external job whose record is gone is not resumed for
  polling after a restart, and a running pipeline loses the step graph its
  sequencer is advancing. The window is hot-reloaded and applies to the next
  sweep; the first sweep lands on the first cleanup tick after startup, so a
  runner restarted more often than daily still enforces its policy. Unset (or 0)
  keeps everything, as before: pruning an operator's history is their decision,
  not the scheduler's.
- **`GET /api/stats` now names the fleet peers it could not hear (#180).** A
  fleet answer is `StatsReply`: the merged aggregate exactly as before, embedded,
  plus `MissingBackends` — each backend whose numbers are absent and why (`not
  reachable`, `no answer before the deadline`, `status 503`, `unreadable
  reply`). `local=true` still answers with the plain aggregate. A fleet number
  that quietly leaves a runner out used to be indistinguishable from a fleet of
  that size.

### Changed

- **The stats fan-out asks every backend at once, each with its own deadline
  (#180).** It was serial, with a 60 s ad-hoc client, no context, and the errors
  dropped: measured against a real fleet, one host that accepted TCP and never
  answered put 60 s in front of the operator who was trying to find out which
  host that was, and their answer was silently missing that host either way. Now
  `dispatch.FleetStats` runs the asks concurrently under
  `dispatch.StatsTimeout` (8 s per backend, overridable through
  `Deps.StatsTimeout`), so a dead peer costs one deadline and the rest of the
  fleet still counts. Answers are collected per backend rather than as they
  arrive, because the merge pools averages pairwise and two identical requests
  must not give two different averages.

### Fixed

- **A fleet listing or a host removal answered with hosts' admin tokens (#187).**
  `GET /api/fleet/hosts` marshalled the live registry entries and
  `POST /api/fleet/remove` replied with the tombstoned one, `admin_token`
  included: one admin-authenticated request collected the admin credential of
  every runner in the fleet, and a routine `tie-fleet hosts remove <id>` — which
  prints the seed's reply — put a retired host's credential on the operator's
  terminal. The token now leaves the seed at exactly one moment, when it is
  minted (the approve reply), plus the config echo of the host that owns it.
  `Registry.List` answers with copies cleared of it, so no future caller can
  marshal a listing that carries it; the registry itself and its 0600 file keep
  it, because that is what the host authenticates with. The comment on
  `api.FleetHost` and the API docs already said a listing does not carry it, so
  this is drift corrected rather than a change of policy.
- **The runner's job-log window was read without the config lock.** The
  scheduler's `MaxInlineLog` accessor closed over the config struct directly, so
  a reload swapping `MaxInlineLogKB` raced a job starting. It now reads through
  the same locked accessor as every other hot-swapped value (a `cfgInt` wrapper
  added for it and `RetentionDays`).

## [0.11.2] - 2026-11-30

### Added

- **A job's complete container log is a file beside the store, served by
  `GET /api/logs/{jobid}` (#180).** The job record now keeps a bounded window of
  the log — head, an elision marker, tail — plus `log_bytes`, the size of the
  whole log. The bytes over the window go to `<JobDBPath>/logs/<job id>.log` as
  the job runs, so a runner's cost no longer follows how much a container
  printed. Measured before the split: one 230 MB value cost ~127x its size in
  heap (30 GB), 41 s of startup, and 2.6 s per collection scan. The endpoint
  authorizes like cancel (DeployKey of the job's handler image) and honors
  `Range`, so a follower pays for the new bytes only. `tie-run logs -f` reads it
  by offset and falls back to the window when it cannot.
- **`tie-runner --rebuild-store <from> <to> [-keep-days N]`** writes the records
  still wanted into a fresh store directory and reports bytes before and after —
  the supported way to reclaim space a delete cannot reclaim (see #182). It also
  retires a job log that predates the cap: the bytes over the cap move to the new
  store's log file, so the new index never holds them.
- **`runner/joblog`**: the log sink behind all of this — bounded inline view,
  spill file, the same head/marker/tail rule for the job's error field (32 KiB),
  and benches pinning that a line costs the window rather than the log.

### Changed

- **Runner config key `MaxInlineLogKB` (default 64).** Sizes the window the job
  record keeps. Hot-reloaded; applies to jobs starting after the reload. Small by
  default because the store costs ~127x a stored value: 64 KiB is ~8 MB of index
  per job, 256 KiB would be ~32 MB.
- **`JobStatus` gains `LogBytes`** (wire field, persisted as `log-bytes`). Absent
  on records written by an older runner, where it reads as 0.
- **`tie-run logs` of a truncated job** prints the window and names the size it
  is not showing rather than passing the window off as the whole log; with the
  job image's DeployKey available it prints the complete log instead.
- **Minimum Go is 1.27.4.** The stdlib advisory GO-2026-6859 (a panic in
  `http.MaxBytesReader`) is fixed only in 1.27.4, and `govulncheck` — part of
  `make check` — flagged every module below it, so CI could not go green. The
  `go` directive names the minimum, not a recommendation: building with an
  older installed toolchain now needs `GOTOOLCHAIN=auto` (the default) to fetch
  it, as CI's `go-version-file: go.mod` does.

### Fixed

- **Tag queries that ask "which subjects hold this relation" no longer pay for
  the longest value in the collection (#180).** `HasRelation` (and a full
  export) walked every value-trie level, and the level count follows the longest
  value: one 230 MB value grew 9.6 M levels, so enumerating 1,395 triples took
  2.6 s — repeatable, and it dominated the list and statistics endpoints. The
  walk now stops at one level past the deepest level a forward association was
  ever stored at (rebuilt on load, monotone across deletes): the same scan
  measures 30 µs on that store. Long values still cost their size to store; that
  is tracked separately.

## [0.11.1] - 2026-11-30

### Fixed

- **fleetcmd rollout: the binary and the runner config roll back as one
  pair.** A failed health check restored the `.prev` binary but left the
  config the new binary required (a store directory replacing a legacy
  database file) — the restored old binary could not open it and
  crash-looped. The swap now snapshots the config as `.rollout-bak`
  alongside `.prev`; rollback restores both before restarting the service.

### Changed

- **fleetcmd rollout: `-health-wait` flag (default 5 min).** A runner that
  imports a large job store loads it before the API listener opens (41 s
  measured for a 620 MB store), so the fixed ~30 s window declared healthy
  cutovers failed.

## [0.11.0] - 2026-11-27

Runner-engine parity ports (#178), each with a regression test.

### Added

- **service: start-on-access and inactivity timeouts are real.** The
  reverse proxy stamps a last-access clock per service (every request,
  every WebSocket tunnel open/close); a background sweep stops services
  past `ServiceInactivityTimeout` through the normal stop path, and
  `ServiceStartOnAccess` wakes a parked service through the normal start
  path — single-flight, with a bounded wait until the backend accepts
  connections. `proxy.Config` gains `Activity`, `WakeOnAccess`,
  `TunnelOpen`/`TunnelClosed` hooks for the runner binary to wire.
- **service: per-service memory caps.** `ServiceMemoryMB` on an image
  entry becomes docker `--memory` with an equal `--memory-swap`; it is
  preserved across re-deploys and never replicated.
- **api: `ScheduledJobCount` in `CapabilityReply`**, filled via an
  optional `Deps.ScheduleCount` (0 without schedules).

### Fixed

- **service: the port pool never hands out a port still bound on the
  host.** A bind probe is now the source of truth: stale queue entries
  are dropped, unbindable ports are never re-queued.
- **service: stale/zombie containers are swept before start**, and a
  failing `docker stop` (a zombie PID can never be stopped) falls
  through to forced removal — name and port always freed.
- **service: running service containers are adopted across restarts.**
  `Restore` re-registers a surviving container and its published port
  instead of recreating it; an operator port pin always wins; stale
  corpses are removed before autostart.
- **server: replicated image entries never adopt peer service-start
  flags** (`ServiceAutostart`, `ServiceStartOnAccess`,
  `ServiceInactivityTimeout`, `ServiceMemoryMB`): placement stays a
  deploy-host decision.
- **server: the deploy test job is skipped when no test input was
  uploaded** (build and report, never run on a meaningless empty
  input).
- **server: a job with an empty `DeployManager` is answered and
  cancelled locally** — the old comparison bounced internal submissions
  to an empty backend URL.
- **proxy: CSS/JS literal rewriting is scoped to the service's own
  context root.** The blanket quoted-root rule corrupted minified
  bundles at syntax level (regex literals such as `/'/g`); now only
  literals naming the context root are rewritten.

## [0.10.0] - 2026-11-27

### Changed

- **runclient: a job's own `ErrorMsg` is no longer a call error** (#162).
  `GetStatus` returns a failed job's record with a nil error; only "no such
  job" is an error (wrapping `ErrNotFound`, for both the new 404 and the
  legacy 200 not-found reply). New `JobError` judges a finished record.
  `ShowProgressCtx` ends on `Done` whatever the outcome (a failed job used to
  be retried ~151 s and reported as "still on" the runner) and keeps watching
  through error markers on a running job.
- `StartRun`/`StartRunCtx` return the job record with an error wrapping
  `ErrJobFailed` for a failed or cancelled job, and an error wrapping
  `ctx.Err()` when the watch is cancelled before the job finishes (it used to
  look like success, with an empty `OutputHash`).
- Watches (`ShowProgressCtx`, `WaitPipelineCtx`, `tie-run logs -f`) stop at
  once on `ErrNotFound`/`ErrUnauthorized` instead of backing off.
- `WaitPipelineCtx` returns an error for a cancelled pipeline and the last
  state seen (not a zero `Pipeline`) when the wait is cancelled.
- The runner answers `GET /api/status/{id}` for an unknown job with 404 (was
  200 with an `ErrorMsg`), as docs/runner-api.md already specified.

### Fixed

- Cover resolver (#168, #169): album-import cover sidecars no longer pull in
  a sibling album's artwork and break ties deterministically; `IndexCollection`
  records only high/medium-confidence covers within two levels and never over
  a legacy thumbnail; a filehost failure while probing embedded pictures is an
  error, not "no cover"; `tie media covers` clears the stale thumbnail when the
  cover changes; the covers docs match the real flags.
- Scheduler: in-flight external jobs were rarely polled (and never timed out)
  once a local or finished job was in the live map (#172).
- tie-runner: a cert push to a runner serving plain HTTP crashed it (second
  listener on the same port); it now switches to TLS in place (#173).
- fleetcmd: `init` overwrote an unparsable config; `os.Exit` in library code;
  `rollout` stamped `--rev` as the version (breaking version-gated reload) and
  deployed stale builds after a failed fast-forward; flags after positionals
  were ignored (#164, #165).
- io/compose: tree entry names readers drop are refused; an `Optional` source
  is skipped only when absent, not on a filehost outage (#167).

### Added

- tie-filehost replication primitives: `GET /-/keys/{store}` (cursor-paginated
  keylist in shard order) and `POST /-/has` (batch membership), with
  `fhclient.Client.Keys`/`Has` (#159).
- tie-exec takes settings from a filehost hash (`-settings-hash`,
  `$TIE_SETTINGS_HASH`) or inline JSON (`$TIE_SETTINGS`) when no `-settings`
  file is given, so remote batch backends can deliver them; the app still
  gets `-settings <file>`. `executor.HandleState.OutputHash` lets an
  external backend report a job's result (#174).
- fleetcmd `cert push` requires `--only` or `--all` and refuses a cert/key
  that do not pair or whose names do not cover every target (#166).
- `runclient.FindJob` (fleet lookup of a job's owning runner),
  `CallRunnerCtx`, `GetStatusCtx`, `GetPipelineCtx`, `PipelineError` (#162,
  #163). In-flight polls are aborted when the watch context is cancelled.

## [0.9.0] - 2026-11-08

### Added

- Cover artwork resolution shared by the CLI and GUI clients: `cover` /
  `cover-source` relations, `client.ResolveCover` (folder/subfolder/parent
  images, embedded pictures, zip archive members) and `tie media covers`.
- Album imports now keep the best cover image for merged/split/tag groups and
  record the cover from zip archive members.
- `IndexCollection` records a high/medium-confidence folder image as the
  collection's `cover` relation on import/backfill.

## [0.8.5] - 2026-11-03

### Changed

- **Minimum Go is 1.27.2 again** (was 1.27.3), so `GOTOOLCHAIN=local` with a
  1.27.2 toolchain builds the module and its clients. A newer toolchain is
  still recommended: 1.27.3 carries stdlib security fixes, and `govulncheck`
  will flag 1.27.2.

## [v0.8.4] - 2026-11-03

### Fixed

Direct `.tie` database access review (tracking issue #156; findings #143–#155, #157):

- Global flags placed after the subcommand are refused with a usage error
  instead of being parsed and silently dropped (`--read-only`, `--file`,
  `-c/--collection`, `-C/--config`, `--reverse-relations`); spellings the
  subcommand itself defines or reads (`get -f` filter, `dump --file`,
  `conf show -c`, …) stay legal (#143).
- The leading global-flag scan no longer stops at `-q`/`-V`/`--format`, so a
  `-f` behind one of them still selects the direct file (#144).
- `-c`/`NewTieClientFor` may name a sibling collection that does not exist
  yet — it is created on first write, as on a server; only the pinned file
  must exist (#145).
- The lock no longer creates a fresh collection file world-readable; new
  `.tie` files are `0600` like the writer opens them (#146).
- `--read-only` is now the load-time snapshot the docs always promised: the
  direct open serves reads from a private reflink/copy of the directory and
  removes it on Close, so a live writer cannot change the answer (#147).
- `dump --file` goes through the shared direct-open rules (validation, blob
  policy), indexes no reverse relations, honours `--read-only` (export
  beside a running server), rejects `--file=` with a usage error, and is no
  longer blocked by an unrelated broken config (#148).
- The in-process entry points (`Webservice.Dispatch`/`DispatchStream`) gained
  the HTTP path's protections: a panicking handler answers 500 instead of
  unwinding the CLI process, the request-size cap is enforced (413), and a
  cancelled context bounds local calls before and after the handler runs
  (#149).
- `In()` ownership: a scoped child shares the parent's open database but
  never owns it — closing a child (or a child whose open failed) can no
  longer close the parent's handle, a successfully opened child is not
  poisoned by the parent's construction error, and filehost overrides are
  part of scope identity (#150).
- Direct-mode config normalization: TOML `ReverseRelations = []` now means
  "index everything" (it used to build an empty index), a symlinked
  `TripleStoreFile` resolves to the target's identity so history lands
  beside the target, and an offline direct open gets no implicit localhost
  filehost — it fails "no filehost configured" like the README says (#151).
- One shared collection-file validator now runs on every direct open path
  (`ConfigForFile`, `NewTieClientFor`, `In`, `dump --file`): an existing
  `X.tie` that is a directory or FIFO is rejected instead of opened or hung
  on; missing siblings stay legal (#152).
- `tie-smb`: the EFFECTIVE read-only state (its own flag OR the tie config's)
  drives validation, warnings and role downgrade; a service with no writers
  exports the share read-only instead of advertising write (smb's
  `WriteUsers()` with zero names means everyone may write); startup loads
  the local collection so a locked database fails at startup with the real
  reason; exit paths release the client and blob cache (#153).
- Read-only collections no longer report success for writes: `Apply`,
  `Update`, `UpdateAdd`, `SimpleUpdate` and `SetValues` return
  `ErrReadOnly`/false and leave the index untouched (#154).
- Deduplication: one request gate shared by the HTTP and in-process paths,
  one local-open helper shared by the direct client and `dump --file`, one
  table of global flag spellings and arity; the stream fallback keeps the
  handler's real error message and no longer pushes the JSON error body
  into a consumer expecting records (#155).
- `CollectionReverseRelations` overrides match `LocalDir` collections (the
  key ignored the namespace, as local resolution does) (#157).

### Breaking changes

- Global construction flags after the subcommand exit 2 with a usage error
  (they were silently ignored before, which is how `--read-only` could
  "succeed" while writing the database).
- New `.tie` files are created `0600` (they used to be group/world readable
  through the lock's create mode).
- A read-only direct open briefly doubles the disk footprint of the
  collection directory (reflink makes it cheap on btrfs/XFS; plain copy
  elsewhere).
- `tie -f` with an upload/import and no configured filehost now fails
  immediately instead of contacting the built-in `http://localhost:1162`.
- `tie-smb` with no write-role users exports the share itself read-only:
  clients see a read-only share at mount time instead of write-capable
  mounts that fail per operation.

## [v0.8.3] - 2026-11-03

### Changed

- **`fleetcmd`: fleet administration is now an importable package.**
  Everything cmd/tie-fleet did lives in `github.com/uidbz/tie/fleetcmd`
  behind `Run(Brand, argv)`; the binary is a three-line main. A Brand
  (CLI name, runner name, auth user, ssh user) rebrands the whole tool:
  the config search paths (`~/.config/<cli>/`, `/etc/<cli>/`,
  `<cli>.toml`), the env namespace (`<CLI>_ADMIN_TOKEN`,
  `<CLI>_INSECURE`), every host-side path rollout and restart touch
  (`<runner>-config.toml`, `/usr/local/bin/<runner>`, the service unit,
  the pid file), and all usage/error text. Distributions that ship this
  tool under their own name no longer fork it; they pin a Brand.

## [v0.8.2] - 2026-11-03

### Changed

- **`executor.External.Submit` also receives the job's settings.** The
  seam handed remote backends only the wire `JobStatus` record, but
  settings deliberately never live on that record (local runs get them
  as `/settings.json`), so a Batch-style backend could not hand its
  container the job settings. `Submit(ctx, job, settings)` passes them
  alongside the record. The interface shipped in v0.8.0 with no
  implementations outside the engine's own tests, so the signature
  change affects nobody mid-flight.

## [v0.8.1] - 2026-11-03

### Added

- **`runclient.CLIName` — branded watch hints.** The job and pipeline
  watch functions print resume advice ("resume with tie-run status
  <id>"), which is a trap in a branded shell whose binary is named
  something else. `runclient.CLIName` defaults to `tie-run`; a shell
  sets it once at startup, exactly like `runclient.AuthUser`.

### Changed

- **Stdlib `uuid` replaces `google/uuid`.** Go 1.27 added a `uuid`
  package to the standard library, and tie already requires 1.27, so
  job and pipeline ids now come from the stdlib — the one external
  dependency the engine extraction had introduced is withdrawn. Ids
  move from random v4 to time-ordered v7: same opaque wire contract,
  same length, but ids now sort by creation time, which reads well in
  logs and keeps store keys insert-ordered. Nothing in the protocol
  inspects an id; `docs/runner-api.md` treats them as opaque strings.

## [v0.8.0] - 2026-11-03

### Added

- **Free-text search (`Search`, `client.Search`, `tie search`).** A new
  read-only request searches named relations with `words` (default,
  cross-field), `substring`, `prefix` and `fuzzy` modes. Matching is
  case-insensitive and accent-folded, and results are ranked deterministically.
  The server derives a transient corpus from the existing in-memory index —
  narrowed through the reverse `tie-type` index when types are supplied — caches
  it per `(relations, tie-types)` and invalidates it on writes. The corpus build
  does no record-file I/O, and **the `.tie` format is unchanged**. Cache size is
  bounded per collection (64 MiB default) by `SearchCacheMaxMB`;
  `DisableSearchCache` turns it off. `client.AudioSearchProfile` and
  `client.FileSearchProfile` are the shared vocabularies for tie-audio and
  tie-fm (the audio profile includes genre and tags). See
  [`docs/search.md`](docs/search.md).
- **`tie -f/--file <path.tie>` opens a database directly, with no triplestore.**
  The CLI builds the same `webservice` + `api.RegisterAll` registry the server
  uses and serves requests in-process, so `get`, `add`, `tag`, `stat`,
  `versions`, `verify`, `dump`, `restore`, `media`, `playlist`, `history` and
  `mount --db` behave exactly as they do against a server. No config file is
  required (one that is found still contributes filehosts, `ImportDest`,
  `PrevVersions` and queries). `-c NAME` selects a sibling `<NAME>.tie` in the
  same directory, which is also how the `<collection>_prev` history is reached.
  The content-addressed filehost is **not** opened: uploads, downloads, imports
  and blob checks still use `[FileHosts.*]`.
- **`client.Config.TripleStoreFile`**, `client.ConfigForFile`,
  `TieClient.Close/Target/IsLocal` and the `webservice.Doer` transport seam, so
  embedders (tie-gui, tie-smb) can open a file in-process too.
- **Exclusive per-collection file locking** (`flock`) in `tiedb`, enabled by
  default in the triplestore and always in direct mode. A server and a direct
  open (or two servers) can no longer write one `.tie` file concurrently;
  `DisableLocking` is the escape hatch for filesystems where flock is
  unreliable.
- **`tie --read-only`** (with `--file`) opens a database snapshot with no writer
  and no lock, so a `get`/`tag`/`verify` can run while a mount or triplestore
  holds the file. Write requests are refused. `client.Config.ReadOnly` and
  tie-smb's `ReadOnly` expose the same mode.
- **`tie --reverse-relations a,b,…`** (with `--file`) narrows the relations
  indexed in reverse, the memory knob for a very large direct database. Empty
  still means every relation (the safe default).
- **tie-smb `TripleStoreFile` / `ReadOnly`**: the SMB server can serve a local
  `.tie` file directly; `ReadOnly` opens a snapshot and downgrades every user to
  read-only.
- **The compute plane: the tie runner engine.** `runner/api` formalizes the
  runner wire protocol as one source of truth — DTOs, a 33-route table with a
  generated manifest and golden fixtures pinning every response shape — and
  [`docs/runner-api.md`](docs/runner-api.md) is the normative spec. On top of
  it: `runner/store` (durable job and pipeline history on the embedded tiedb
  engine, retention reaper included), `runner/scheduler` (resource-pool
  admission, queue, external-backend polling seam), `runner/executor`
  (container execution, the `#!TIE` stdout marker protocol, and the seam for
  remote batch backends), `runner/pipeline` (step-graph sequencing over
  composed inputs), `runner/service` + `runner/images` (deployed services,
  persistent ports, the deployed-image registry), `runner/fleet` + `runner/sec`
  + `runner/dispatch` + `runner/imagecheck` (multi-runner fleets: registry
  with join/approval, image replication, cert push, capability routing),
  `runner/deploy` (build-from-project deployments via the container CLI) and
  `runner/server` (the assembled HTTP surface). New binaries: **`tie-runner`**
  (the daemon — jobs, pipelines, services, deploys, fleet membership and the
  `/service/*` reverse proxy; config hot reload, TLS hot swap, graceful
  shutdown), **`tie-run`** (the execution client — run/status/logs/jobs/queue/
  capacity/cancel/services/deploy/pipeline/version), **`tie-exec`** (the
  container entrypoint) and **`tie-fleet`** (fleet admin — status/rollout/
  hosts/cert/reload). `io/compose` lifts the input-selection and tree-
  composition primitive into the shared io layer, and `runclient` is the
  client library the CLI — and any embedder — drives. The only new module
  dependency is `google/uuid`.

### Changed

- **The build now requires Go 1.27.3**, and `golang.org/x/text` is v0.39.0.
  `govulncheck` flagged GO-2026-6809 (crypto/x509 in Go 1.27.2) and
  GO-2026-5970 (an infinite loop in x/text 0.29.0); both are fixed in these
  versions. `tie-9999.ebuild` tracks the Go requirement.
- **`tie dump --file` now takes the collection lock** and fails with
  `locked by another process` while a live triplestore holds the file, instead
  of silently reading a file a server may still be writing. It still needs no
  config.
- `tie version` reports a direct triplestore as `triplestore (local file)` with
  the file path, and does not probe filehosts when no config was loaded.
- `tie conf show` gained a `db-file` row and shows `file:<path>` for the
  triplestore in direct mode.

### Fixed

- **Search results are deterministic again.** Equal-scoring fields are picked
  with a total order (score, relation, value), so a corpus rebuild after a write
  can no longer reorder hits by map iteration order (#131).
- **Search corpus keys are unambiguous and bounded.** Names are length-prefixed
  and sorted, key bytes and an entry cap count toward the cache budget, and stale
  corpora are dropped as soon as a search sees the new generation (#132, #136).
- **`client.SearchPage` exposes the index revision**, so paging across a write
  can restart; empty replies encode `matches: []` instead of `null` (#133).
- **`tie search --type` accepts registered custom dir-types** such as
  `live-album`, while still rejecting typos (#134).
- **Search input is clamped before it is allocated** (rune truncation, capped
  relation/type/weight names), and corpus builds no longer re-walk the value
  trie for repeated values or snapshot unrelated relations (#135, #137).
- **Warm search and fuzzy matching allocate less**: the per-subject field-score
  slice is reused and fuzzy edit distance uses stack buffers with an early
  exit (#138, #139).
- **Search documentation matches the implementation** (invalidation points at
  the user-write paths, scoring is mode-specific, and the CLI total is the TTY
  note; scripts use `client.SearchPage`) (#140).

## [v0.7.4] - 2026-10-20

### Added

- **`GET /-/version` on the triplestore**, answering the same JSON the filehost
  does — `{"server":"tie-triplestore","build":{version, commit, date, dirty,
  goVersion}}` — at the access level of a read request. The RPC `Version`
  request was only reachable by a client that speaks the envelope and
  authenticates, so an operator with curl could identify a live filehost and not
  a live triplestore. `version.WriteJSON` is now the one writer both servers
  use, and `client.TripleStoreVersion(url)` is the client twin of
  `client.FileHostVersion`.

### Fixed

- **A binary installed by `contrib/install.sh` reports the version it was built
  from.** The installer built with `-buildvcs=false` and no `-ldflags`, which
  strips both the injected version and the VCS build info the `version` package
  falls back to — so `tie --version` and `GET /-/version` on a production
  filehost answered `dev`, and a running service could not be identified. It now
  injects `git describe` from the checkout (or `sudo VERSION=v0.7.3
  ./contrib/install.sh` from a tarball), the way the Makefile and the ebuilds do.

## [v0.7.3] - 2026-10-18

### Added

- **`tie verify` now sees a directory that is present but unreachable.** Two new
  finding kinds: `pathless-dir` (a dir-typed node carrying a name, a parent edge
  and a manifest link but no `path` triple, so no path-based view can list it)
  and `path-mismatch` (a directory whose `path` claims a location none of its
  parents is at, so the branch its own path names does not list it). Each row
  carries what a repair needs — the recorded name and the path to restore, or the
  claimed path and where a parent actually lists the node. The findings wire
  format is unchanged; only new `kind` values appear.
- **A lost structural marker is re-derivable.** A node carrying a `path` triple
  but no `tie-type` — only directory nodes have paths — is reported as
  `missing-tie-type`, joins the tree scan instead of leaving its children
  looking dangling, and `repair plan` adds the `(uid, tie-type, directory)`
  triple back.
- **`tie repair plan` can put those directories back.** A node that lost its path
  gets `<live parent path>/<recorded name>` added; a node whose path and parent
  disagree adopts the path it claims, creating any missing intermediate directory
  as part of the same plan. Both are additions, so a node can be reached from
  both places until the old edges are reviewed; `--drop-stale` also deletes the
  parent edges that contradict an adopted path.
- **`tie repair relink` rebuilds what a re-home flattened.** Every directory
  links the immutable `tiedir` manifest it was imported from, and that manifest
  records each entry's content hash and name — so containment is recoverable.
  Relink re-asserts the recorded `(child, parent, directory)` edge for every
  child whose only parents today are recovery directories, resolving a
  subdirectory entry through the manifest it is the snapshot of rather than by
  name; a child under a live directory is left alone. It plans by default,
  journals what it applies, and `--drop-stale` removes the recovery-directory
  edges the recorded one replaces.
- **The client can be bounded and cancelled.** `TieClient.SetTimeout(d)` reaches the
  triplestore deadline that was already there, and every façade call gains a
  `…Context` variant — `GetContext`, `ExpandContext`, `QueryContext`, `AddContext`,
  `SetContext`, `DeleteContext`, `BatchContext`, `ReadTieDirContext`,
  `DownloadContext` / `DownloadFromContext` / `DownloadSizeContext`, `UploadContext`
  and `UploadOptions.Context`. The filehost layer carries it too:
  `fhclient.StatContext`/`GetContext`/`GetContentContext`/`GetRangeContext`/`PutContext`,
  `getlib.ReadFileContext`/`ReadBytesContext`/`DownloadFileContext`/`TotalSizeContext`/`IsDirContext`
  and `getlib.Cache.ReadFileContext`, and `putlib.PutConfig.Context` stops a directory
  walk between items. The existing methods keep their signatures and behaviour.
- **A query can ask which subjects hold a relation.** `QuerySpec.HasRelation`
  (wire field `hasRelation`) keeps only subjects carrying at least one triple
  under a named relation, whatever its value — `MissingRelation`'s mirror, and
  usable as the seed on its own. That is the question neither query direction
  could ask before, because both key on a *value*. In `tiedb` it walks the
  forward index (no index is keyed by relation alone) and answers one entry per
  subject, so `Expand` is what shows all of a subject's values. `verify` now
  enumerates path-carrying nodes this way instead of only the ones an edge points
  at, so a directory whose structural marker is gone is reported even when it has
  no children and no parent edge; `repair plan` re-derives the marker **and**
  re-homes the node under the directory its path names, in one pass.

### Fixed

- **A filehost that accepts the connection and never answers no longer parks the
  caller forever.** The shared transports `client.HTTPClientFor` builds carried the
  inherited dial and TLS-handshake timeouts and nothing after them, so a request to
  a half-dead filehost — or an NFS-backed store on a sleeping server — never
  returned, and with it any verify pass, blob stat, mount read or GUI thumbnail
  worker. Those transports now set a response-header deadline (30 s, overridable
  through `client.FileHostResponseHeaderTimeout`), which bounds the wait for an
  answer without touching a slow transfer of real bytes.
- **A tree read reports what failed.** `ReadTieDir` wrapped every error as
  `error:'…'` and dropped the cause, so a caller could not tell a cancelled
  listing from a triplestore failure or a missing node. The message is unchanged
  and the cause is now wrapped, so `errors.Is` reaches `context.Canceled` and
  `ErrNotFound`.
- **A directory whose structural marker is gone is still seen as a directory.**
  `Verify` seeded its tree universe from the reverse `tie-type: directory` query,
  so a node carrying a `path` but no `tie-type` was in neither universe: it
  escaped every check, each of its children's edges answered as a **dangling
  parent reference**, and `repair apply --fix` moved a folder's contents up a
  level — re-parenting them to the grandparent, away from the directory that is
  sitting right there. Such a node now joins the tree scan, is reported, and
  repair re-derives the marker from the path.

- **A re-home no longer leaves a directory whose path contradicts its new
  parent.** `tie verify --repair` re-homed every orphan — files and directories
  alike — flat under one `tie:/restored/<date>/`, while the directory kept the
  `path` triple of the branch it came from. The node was reachable again but in
  the wrong place, and the branch its own path named no longer listed it. A
  directory that still carries a path now goes back under the directory that
  path names (its levels created if missing); only what has no path to go by —
  files, and directories whose path is gone too — lands in the recovery
  directory.

- **A directory that lost its `path` triple is no longer mistaken for content.**
  `Verify` split the dir-typed universe on the presence of a `path` triple, so a
  live tree node whose path had been destroyed was filed as a tiedir snapshot
  blob: `--check-blobs` HEADed its DirUID on the filehost and reported a **false
  `missing-blob`** for a folder whose content was intact, while the real defect —
  that folder is invisible in tie-view, tie-fm and the mount — went unreported and
  `tie repair plan` answered "planned 0 operations". Worse, its children's edges
  then looked dangling, which seeded the node as a ghost candidate: `repair apply
  --fix` cut its children loose to the nearest live ancestor and, for a node with
  no name or size triple left, deleted every triple it still had — including the
  link to its manifest. The universe is now partitioned on the structural test
  repair already used (referenced by someone's `tiedir-hash` edge ⇒ content
  snapshot; otherwise a tree node), such a node is never blob-checked, and the
  ghost loop refuses to delete any dir-typed node that still carries a manifest
  link, a name or a parent edge.

## [v0.7.2] - 2026-10-18

### Fixed

- **An interrupted download no longer leaves a truncated file where a complete
  one should be.** `getlib.DownloadFile` wrote each entry straight to its final
  path, and the checksum that catches a short or tampered transfer only ran
  after those bytes were already sitting there under the right name. Callers
  that materialize blobs by content address — tie-gui's cache, the mounts,
  `tie download` — treat "the file exists" as "the file is complete", so one
  cancelled request or dropped connection poisoned the cache permanently. Each
  file is now staged in a sibling temp file, fsynced, and renamed into place
  only once its bytes have hashed to the address they were fetched under; any
  failure removes the staged file, so a failed download leaves nothing at the
  final path. Downloaded files land with mode 0644 rather than whatever the
  umask allowed.

## [v0.7.1] - 2026-10-18

### Fixed

- **The filehost read cache no longer holds one file descriptor per cached
  blob.** Indexing `CachePath` at start-up opened every cached file and kept the
  handle open, so a cache of any size exhausted the process descriptor budget
  before the listening socket could be created: with 3 000 cached blobs and
  `ulimit -n 512` the server died with `socket: too many open files`, and a
  supervisor that respawns (`Restart=on-failure`, OpenRC `respawn_max=0`)
  restarted it every few seconds forever — the log said it was starting, and
  every connection was refused. Descriptors now belong to the handle that is
  reading and close with it: 3 000 adopted entries cost 7 descriptors, and
  eviction is still safe mid-read because an open fd survives the unlink.

- **The filehost binds before it says it is listening.** Its serve block logged
  `listening` and *then* called `ListenAndServe`, so a port already in use — the
  usual upgrade mistake, the old instance still holding 1162 — printed a log
  line claiming a server existed. It now opens the socket first and logs the
  address the socket actually got.

- **The blob-store dir index is built by the reaper, not at start-up.** Building
  it opens every blob in the store; on a large cold store that was minutes with
  the listener still closed, and a respawning supervisor restarted the scan
  before it could finish. Start-up now only reads the index.
- **An incomplete dir index is never trusted to mark.** The index file can
  appear without ever having seen the store (the first directory-blob upload
  creates it with one line), and the cheap repair path only looks at blobs newer
  than that file — so every directory predating it was invisible and the blobs
  under it were swept. The index now carries a completion marker, and a scan
  interrupted by a crash is redone rather than trusted.

## [v0.7.0] - 2026-10-17

### Added

- **`ReapDryRun = true` in the filehost config**: every reap pass runs the whole
  mark phase and logs one line per blob it *would* remove (store, hash, expiry)
  plus a `wouldRemove`/`keptReferenced` summary, deleting nothing. The reaper is
  destructive, time-based and cross-store; this is how you check a retention
  policy against a real store before trusting it.
- **`tie del` chooses its shape with flags**: `del KEY VALUE1 VALUE2`,
  `del KEY --relation VALUE1`, `del KEY --all`. It also reports how many triples
  it deleted, and a failed query or write is an error rather than a message on
  stderr with exit 0.
- **`tie get --not VALUE`** (repeatable) excludes rows, and so does the `!VALUE`
  spelling — instead of a leading dash, which the flag parser ate.
- **Keys from a pipe.** `get`, `stat`, `download` and `tag set` read keys from
  stdin, one per line, with `-` or `--stdin`:
  `tie tag files jazz | cut -f1 | tie tag set --stdin mellow`. `--stdin` is the
  spelling that survives arguments written after it; a lone `-` stops the
  argument parser, so `tag set - blue` is refused rather than run with no tags.
- **`tie conf show`** prints what an invocation actually resolves to: the config
  file it loaded, the collection after `-c`/`DefaultCollection`, the namespace,
  the triplestore URL, the credentials name, the filehosts an upload would pick
  and their URLs, the dir-type import templates and `PrevVersions` — as rows, so
  `tie conf show | grep triplestore` and `--format json` work. Passwords are
  never printed. Config resolution (flat keys vs `[Collections]`, two URL keys,
  `-c` vs `--collection`, the file search) is the likeliest place to be pointed
  at the wrong store, and this makes it visible.
- **`$TIE_CONFIG`** names the config file to load, between `-C/--config` and the
  default name. The search order — `-C`, `$TIE_CONFIG`, `./config.toml`, the user
  config dir (`~/.config/tie`), the system config dir (`/etc/tie`) — is now
  documented on the flag and in `tie conf`'s help.
- **`tie repair plan` and `tie repair apply` — the fsck pipeline.** Each stage
  reads the previous one's stdout, so the plan can be inspected, saved, edited
  or replayed before anything destructive runs:
  `tie verify | tie repair plan | tee plan.tsv | tie repair apply`. A journal is
  a plan record with a timestamp in front, so `repair apply` accepts a journal
  and replays it. This replaces `verify --fix --dry-run --journal`, which stays
  working for one release but is deprecated.
- **Global `--format tsv|json|table` on `tie`.** One format for every listing
  command — `get`, `dump`, `upload`, `stat`, `tag list|files|untagged|show`,
  `versions list`, `media index|backfill|restat`, `import` — instead of `--json`
  on two of them and nothing elsewhere. The default is the aligned table on a
  terminal and TSV on anything else, so a pipe or a script keeps getting
  machine-readable rows. `--format json` keys each row by its column names
  (`{"key": …, "value1": …, "value2": …}`); the table names its columns. A bad
  `--format` is a usage error (exit 2). `upload --json` and `stat --json` still
  work and mean `--format json`.
- **`tie import` prints data on stdout: `hash<TAB>virtual-path` per imported
  item**, the same shape `tie upload` prints, so `tie import … | cut -f1` gives
  the hashes. Items are reported once the batch carrying them has been
  committed, so a reported item is a stored one. The library hands them to
  `TieClient.OnImport`; the CLI prints them, an embedder gets the callback.
- **Global `-q` / `-V` on `tie`.** `-q` reports errors only, `-V` adds what the
  library does per file; the default sits between them (warnings and history
  changes, which is what the library printed before). They set the level of the
  `slog` logger the CLI wires to stderr.
- **`TieClient.Logger *slog.Logger`** is where the library reports what it
  notices but cannot return — a file it could not classify, a superseded child
  it versioned away, a destination template that did not apply, several UIDs
  claiming one path. The zero value is silent, so an embedder (tie-fm) is never
  written to and can capture everything by setting one handler.
- **`tie restore` streams the dump instead of loading it whole.** A TSV backup
  used to be parsed into one slice and sent as one `Batch` request: a 2M-triple
  dump was hundreds of MB on both ends, held one request slot for the whole
  transfer, and if it failed nothing had been applied. It now reads the file
  incrementally and sends 5 000 ops per batch, syncing after each, so an
  interrupted restore keeps what it already applied and re-running it merges
  (adding a triple twice is a no-op). Progress counts on stderr, updating in
  place on a terminal. `--drop` still refuses to touch the collection until the
  whole input parses: a file is validated in a first pass, stdin is spooled to a
  temp file first. New `client.RestoreStream` does the work; `client.Restore`
  keeps its signature and is now chunked too.
- **`tie-smb`: the tie filesystem over SMB2/3.** A standalone server
  (`cmd/tie-smb`) exports the same live tag-derived tree as `tie mount --db`
  (`query/`, `files/`, `tags/`) as a single SMB share, pure Go via
  `github.com/go-filesystems/smb` (SMB 2.1/3.0/3.0.2, NTLMv2, signing) — no
  Samba. TOML config with `[[Users]]` read/write roles (same role model as
  tie-filehost), graceful SIGTERM shutdown, systemd unit with
  `CAP_NET_BIND_SERVICE`. Full write parity with the mount: create/write/
  rename/mkdir/delete under `files/`, tag and dir-type editing under
  `tags/`. tie names are escaped reversibly into SMB-legal display names
  (`~XX` hex for illegal bytes, trailing dot/space, reserved device names).
  See [docs/smb.md](docs/smb.md).
- **Transport-agnostic tree core (`io/tiefs`).** The query/path/meta/write/
  cache semantics of the `--db` mount moved out of `io/fuselib` (now thin
  adapters) so FUSE and SMB share one implementation. `io/smbfs` is the SMB
  adapter (`filesystem.Filesystem` + `Opener` + `WritableFile`).
- **Delete support in the client (`client.DeleteFile`/`client.DeleteDir`)**:
  unlink a file from one directory (shared content keeps its metadata),
  remove empty directories; wired to FUSE `Unlink`/`Rmdir` and to SMB.
- **Tests:** `io/smbfs` escaping/resolution unit tests, live-store tests,
  and an end-to-end SMB integration test using
  `github.com/hirochachacha/go-smb2` as a test-only client.

### Performance

- **An imported file is opened twice instead of five times.** The uploader
  opened it to hash it, again to read the head for media-type detection, and a
  third time to stream it; the client then opened it to classify it and a fifth
  time to read its embedded tags — which re-ran the same 261-byte sniff. Now the
  uploader hashes and captures the head in one open, and one `ingest` answers the
  tie-type and the tags from a single open (the archive refinement included).
  The content read per file: 5.9 µs / 1 642 B / 33 allocations, now 4.4 µs /
  1 202 B / 29 — and on a network mount the saving is the two extra opens, which
  is where the real cost was. A re-import of unchanged content skips the
  streaming open too (#51's HEAD-skip), so it costs two opens in total.
- **The tag facet list stops reading the collection twice.** `CoTags` — "given
  the tags I've already filtered by, which further tags exist?" — resolved the
  matched set once to enumerate its keys (decoding all three strings of every
  triple, sorting them, building maps) and then resolved every matched key again
  to read its tags. It now resolves each association once, only to learn the
  subject it names, never decodes a key at all, filters tag edges by relation id
  before the record read, and deduplicates tags by value id so a tag carried by
  a thousand files is decoded once. 2000 files × 8 tags from a pool of 40:
  1.7 ms / 986 kB / 26 173 allocations, now 0.75 ms / 377 kB / 3 002.
- **Ordering by a relation's value reads that relation, once.** Sorting keys by
  one of their relations (`--sort-by-value`, the album and playlist views) asked
  each key for its value through `Get`, which runs a whole Sort — resolve,
  decode, order, build nested maps — to answer one lookup, once per key. The
  value lookup now walks the key's forward associations filtered by relation id
  and resolves only the matches. Ordering 2000 children by `year`: 4.0 ms /
  3.85 MB / 49 647 allocations, now 2.6 ms / 2.12 MB / 29 646.
- **Reading one relation of a busy node reads only that relation.** `Sort`
  resolved every association's record from disk and then dropped the ones whose
  relation string differed from the filter. The relation id is already in the
  association key, so the filter is resolved to an id once and non-matching
  entries are skipped before the record read; a filtered query also stops
  preallocating a slot per association. `Get(hub, rel)` on a node holding 2000
  relations: 409 µs / 307 kB / 12 167 allocations, now 13 µs / 922 B / 13
  allocations.
- **`tie verify --check-blobs` runs 16 HEAD requests at a time.** It used to
  ask for one blob per round trip, so a library with a million files cost a
  million sequential requests — hours. With a small worker pool the same check
  takes minutes (measured: 400 HEADs at a 5 ms round trip, 2.07 s sequential
  vs 139 ms pooled). The filehost transports also keep 32 idle connections per
  host instead of the stdlib's 2, so the concurrent workers stop paying a fresh
  TCP handshake per request.

### Fixed

- **The module now requires Go 1.27.2.** `govulncheck` flagged ten standard
  library vulnerabilities the code does reach — `net/http`,
  `net/http/internal/http2`, `net/textproto` and `crypto/tls`, which is most of
  what tie is made of — all fixed in that release. CI reads the version from
  `go.mod`, so the gate and the build cannot drift apart.
- **A webservice that cannot bind no longer says it is listening.** The log line
  came before the socket existed, and `examples/webservice/server` discarded the
  error, so a port already in use looked like a server that had started. It binds
  first, logs the address it actually got, and the example reports the failure and
  exits 1.
- **A re-upload racing the reaper no longer loses the blob.** A dedup upload
  checked that the bytes were on disk, and recorded their retention afterwards; a
  reap pass running in between deleted the blob and dropped its index entry, so
  the upload answered 200 for bytes that were gone and the triple store kept
  triples pointing at nothing. The check and the record now happen together under
  the retention lock the sweep already holds, so either the upload lands first
  (the sweep's re-check skips the blob) or the sweep does (the upload sees no file
  and stores the body it still has).
- **One shape for every error**: `tie <command>: what went wrong`, in lower case,
  with no second `Error:` inside the message. `tie: Add Error: …` and
  `tie: Need 1 arg: tag` are gone; the command that failed is named, so a nested
  failure reads `tie tag files: …`. `staticcheck`'s ST1005 is enabled, so the
  style is enforced from here on.
- **Progress bars only render on a terminal.** On a pipe, in cron or under `-q`
  they used to write thousands of carriage-return frames to stderr; now they
  count bytes silently and the log stays readable. `-q` had always promised this
  in its help text.

- **An empty listing no longer prints a table header**, and `--format json` on
  an empty result answers `[]` rather than `null`.
- **`tie verify`'s duplicate-path claims printed in map order**, so the same
  store reported differently from run to run.

- **`--collection X` now means X everywhere.** The client is bound to one
  collection, and the extra `collection` argument that many methods took was
  honoured by only some of their internal calls: `tie import --collection X`
  wrote the file triples into X but created the directory nodes in the default
  collection, leaving parent edges pointing at DirUIDs X has never heard of
  (what `verify` reports as dangling parent references). `WriteFile` and
  `RepairOrphans` mixed them the same way. The argument also named a config
  entry loosely: `--collection music` wrote to a collection literally called
  "music" instead of the `[Collections.music]` entry's collection.
- **A mount rename can no longer move a directory inside itself.** `mv a a/b/x`
  over the FUSE mount or SMB succeeded and left the subtree unreachable from the
  root — the cycle `tie verify` reports. It is refused now (EINVAL on the mount),
  and a rename onto the same name is a no-op, as POSIX defines it.
- **Two concurrent `mkdir`s no longer mint two directories.** `MkTieDir` asked
  "is there a UID for this path?", saw none, minted one and wrote it — so two
  creators racing on one path (two imports, a FUSE `mkdir` against an import, an
  SMB client) both wrote, which is where the duplicate-path state `verify`
  reports comes from. There is now a `MkDir` request that does the lookup and
  the writes under one lock on the server and answers with the UID the path
  actually has. `MkTieDirAll` also walks top-down passing each level's UID to
  the next: one request per level instead of up to three round trips per level.
  "Already exists" is the sentinel `client.ErrDirExists` rather than an error
  string matched with `strings.HasSuffix`, and virtual `tie:/…` paths are split
  with `path`, not `filepath` (which would break on Windows).
- **A mount write that cannot be committed keeps its bytes.** `Close()` on a
  staged FUSE/SMB write committed and then always deleted the staging file, so
  if the filehost or triplestore was unreachable the user's just-written file
  was gone — silently, because most applications ignore the error from
  `close()`/`release()`. The bytes are now moved to a spool
  (`$TIE_SPOOL_DIR`, else `$XDG_STATE_HOME/tie/unsaved`) named after the
  intended path, logged, and named in the error.
- **One path from a collection to its filehost.** `ResolveHost(name)` and
  `ResolveHosts(collection, explicit)` answered the same question separately,
  and every caller hand-rolled the `[FileHosts]` lookup afterwards. The
  visible bug: `tie verify -c other --check-blobs` asked the *client's*
  collection's filehost, so every blob of the other collection was reported
  missing. `ResolveHostIn(collection, name)` is now the single path, used by
  upload, verify, repair and the CLI.
- **Mount inode numbers are derived from the key, not remembered.** The
  FUSE/SMB inode map grew by one entry per distinct key ever listed and was
  never pruned — a slow leak in a tie-smb server that runs for months — and
  because the numbers came from a per-process counter, the same file changed
  inode when the mount restarted. They are now 64-bit FNV-1a of the key:
  stable across restarts, no map, no lock. Collisions are possible and
  tolerable (two files would look like hard links); 0 is never handed out.
- **`tie verify --fix` refuses to repair when the index check reported
  problems in the same run.** The tree scan it repairs against is seeded by
  reverse queries, so with an inconsistent index it can contain phantoms or
  miss children — and the repairs are destructive. Fix the index first
  (`tie verify --index --repair`). A `--fix --dry-run` still prints its plan,
  since printing changes nothing.
- **Re-importing a library no longer re-sends it.** `putlib` now asks
  `HEAD /{hash}` before streaming a body and skips the upload when the filehost
  already holds that content address (the answer must also report the same
  length, so a 200 from something that is not a tie filehost is never taken as
  "stored"). Benchmark, re-importing an unchanged 20-file/640 KiB tree:
  1.5 ms / 3.67 MB → 0.8 ms / 0.96 MB in-process; over a network the body bytes
  are the difference.
- **A symlink to a directory no longer aborts a tree import.** It was
  classified by `Lstat` as a file, hashing failed with "is a directory", and the
  whole import stopped. Links are now followed, with the real paths of the
  directories on the current path tracked so a link back up the tree is reported
  as a loop instead of recursing forever. A dangling link is reported by name.

- **Filenames containing TAB, LF or CR no longer corrupt tie directory
  manifests.** Such a name is legal on Linux and used to be written raw into a
  TAB/LF-delimited manifest line, so the line failed to parse and every reader
  skipped it: the file disappeared from `download`/mount, and the reaper's
  `dirChildren` never saw the child, leaving a referenced blob unprotected.
  Names are now percent-encoded (`%`, TAB, LF, CR) in the filename column; the
  line structure and the `tiedir-v2` header are unchanged, and decoding is
  lenient so manifests written before this still read back. A name that cannot
  be represented at all (a backslash, a separator on Windows) is now refused at
  upload instead of being stored and silently dropped.

### Breaking

- **`Associated` answers with rows.** Its reply field was `Result`, a
  `tiedb.TripleSet` — nested maps keyed by subject, relation and value, which
  made the JSON order-nondeterministic and cost a map allocation per value. It is
  now `rows`, the same `[]tiedb.Row` shape `Query`/`Expand` return, ordered by
  subject. `client.Associated` is deprecated in favour of
  `Query(QuerySpec{Terms: []string{key}, Reverse: true, Filter: matchValue1, Expand: true})`,
  which is the same read with pagination and multiple terms.
- **`tiedb` result shapes are flat.** `Get(key, relation)` returns the relation's
  values (`[]string`) and `GetReverse` its subjects; `GetPage` returns the
  ordered page and total; `QueryTags` drops its leading map view. `TripleSet`,
  `Value1`, `Value2` and `Unit` are gone, along with their `Has`/`ForEach*`
  helpers. Measured on the query path: 1.87 ms → 1.66 ms, 1.25 MB → 630 KB,
  10 036 → 6 013 allocs; a single `Get` drops from 912 B/13 allocs to 160 B/8.
- **`client.Config.Webservice` is gone.** It was the name of the triplestore URL
  before `TripleStoreURL`, and it was honored as an alias since v0.5.0. A config
  that still uses it is now refused with a message naming the replacement, rather
  than loading with an empty URL. The Python client reads both keys and writes
  `TripleStoreURL`, so configs stay interchangeable.
- **The wire protocol is a registry, not sixteen copied files.** A request type
  is now its struct plus a handler function; the registry owns decoding, the
  access check, encoding and status codes.
  - `webservice.NewWebservice(config)` takes no request slice; call
    `api.RegisterAll(ws)` (or `webservice.Register(ws, id, access, handler)` per
    type).
  - Request types lose their `Reply(env)` and `New()` methods, and the
    `RequestInterface` they implemented is now just `RequestID { GetId() string }`.
  - The client transport is generic: `webservice.Call[*api.AddRequest, api.AddReply](c, req)`
    replaces `c.Run(request)` + `ws.ReadReply[T](reply)`, so a request and a
    handler that disagree about the reply shape no longer decode into the wrong
    type at runtime.
  - The read/write classification is stated at registration; the separate
    `readRequests` map is gone, and `ws.AccessFor(id)` reports what a request needs.
  - **The wire format is unchanged**: same request JSON, same reply JSON, same
    status codes, same NDJSON dump.
- **One vocabulary for relations.** `client.TieProperty` (the stringer-generated
  int enum), its `tieproperty_string.go` and the `str()` helper for it are gone;
  relations are typed string constants — `const RelTag Relation = "tag"`. Library
  signatures that take a relation now take `Relation` (`RowValues`, `RowFirst`,
  `RowHas`, `RelateFiles`, `MediaRelation.Relation`). **Stored data is unchanged**:
  the constants render exactly the strings the enum produced, pinned by a test.
- **Dead API surface removed**: `tiedb.Debug`/`tiedb.Info` (call `slog`
  directly), `webservice.Config.UserNamespace`, `webservice.GetAccount` and the
  `Environment.Account` field — no request type ever read them.
- **`putlib.PutConfig.PathToWorkdir` is gone.** It wrapped the upload in
  `os.Chdir`, which is process-global: it moved the working directory out from
  under every other goroutine, a race waiting to happen once the library runs
  inside FUSE or SMB. Nothing ever set it.
- **`metadata.HexHashBlobPolicy` is now `tiedb.HexHashBlobPolicy(metadata.IsHexHash)`.**
  `metadata` describes formats and had no business importing the storage engine;
  the engine offers the policy and the caller supplies the hash-shape rule.
- **`client.InitKey` and the unused `Config.key` field are gone.** The
  content-address key now exists once, in `metadata`; everything that needs an
  address goes through `metadata.NewHash` / `metadata.HashReader`.
- **The package in `io/tiefs` is named `tiefs`, not `tiesfs`.** The import path
  is unchanged; the identifier you write is (`tiesfs.Tree` → `tiefs.Tree`). The
  directory and the package disagreed, so grep found neither consistently.
- **A wrong argument list is a usage error (exit 2), not a generic failure (1)**:
  `tie tag rename one`, `tie add k v`, `tie upload` with no file. Their messages
  changed too — `Need 2 args: tag, newname` is now
  `tie tag rename: tag rename takes TAG and NEWNAME`.
- **`tie del KEY '*' '*'` no longer deletes anything.** `*` is a shell glob: an
  unquoted `tie del key * *` in a non-empty directory deleted
  `(key, first-file, second-file)`, and the quoted form printed a "not
  implemented" hint and exited 0. The wildcard forms are now a usage error (2)
  that names `--relation` and `--all`.
- **`tie tag set -` is refused.** Everything after a lone `-` never reaches the
  command, and a tag set with no tags clears them — so the spelling that looked
  like reading from a pipe would have wiped tags. Write `tag set --stdin TAGS...`.
- **`tie` no longer writes a config file.** Every invocation used to create a
  default config in the user config dir when none was found — including
  `tie --help` and a typo. Now only `tie conf create` writes one; a command that
  needs a config fails with exit 2 and says to run it, or to point at a file with
  `-C` or `$TIE_CONFIG`. `conf create` with no argument creates the file this
  invocation would have loaded (the `-C`/`$TIE_CONFIG` value) rather than always
  `config` in the user config dir.
- **`conf`'s `c` alias is gone.** It read like the global `-c` (collection), so
  `tie c create` looked like "create in collection c".
- **`tie verify` follows the fsck exit codes**: 0 clean, 1 problems found, 2
  usage error, 4 could not run. An unreachable triplestore or filehost, and a
  partial report, now exit **4** instead of 1, so a cron job can tell a damaged
  store from a damaged network. `--dry-run` without `--fix` is a usage error
  (2).
- **`tie verify`'s report is rows on stdout, not prose on stderr.** Both the
  index cross-check and the tree scan answer four tab-separated columns —
  `kind`, `subject`, `value1`, `value2` — sorted, so `tie verify | sort | cut -f1
  | uniq -c` works and two runs against one store agree. Index count rows carry
  `(count)` as their subject. The summary lines (`OK: …`, `Repaired N …`,
  `Journal: …`) stay on stderr. `--fix --dry-run` prints its plan as
  `op key relation value note` rows with the values untruncated, and the fix
  journal uses the escaped codec instead of csv quoting.
- **`tie dump` writes escaped TSV, not quoted TSV.** A field containing a tab,
  newline, carriage return or backslash is written with the PostgreSQL COPY
  escapes (`\t`, `\n`, `\r`, `\\`) instead of being wrapped in quotes with
  doubled quotes. One record stays one line, and `cut`, `awk` and `sort` no
  longer see `"…"` artefacts in front of the column they asked for. `tie
  restore` reads the new format and still accepts dumps written in the old
  quoted form — except a quoted field holding a real newline, which cannot be
  recovered line by line; re-export it with the current `tie dump`.
- **`tie get` output is sorted: by key, then relation.** The relations of a row
  live in a map, so the same query printed its rows in a different order on
  every run, which made `diff`, `comm` and golden tests useless. Values keep the
  order the store returned them in.
- **`tie import`'s stdout rows carry four columns** — `hash`, virtual path,
  tie-type, size — where they used to carry two. `cut -f1` still gives the
  hashes.
- **`tie import --albums` no longer reads the confirmation from stdin.** It asks
  on stderr and reads the answer from the controlling terminal (`/dev/tty`), so
  a pipe or `/dev/null` on stdin — cron, `xargs`, a script piping something else
  in — can no longer swallow the prompt (silently aborting) or answer it by
  accident (a first line starting with `y`). With no terminal to ask on it
  refuses with exit 2 and says to pass `-y`. Ctrl-D at the prompt is a refusal.
- **`tie version` is now a health check.** It answers one row per component —
  `component<TAB>version<TAB>url` — instead of an aligned human table, prints
  `unavailable` in the version column for a server it cannot reach (the reason
  goes to stderr), and exits 1 when any configured server is unreachable.
  `tie version | cut -f2` and `tie version >/dev/null; echo $?` now mean
  something.
- **`tie media index` / `backfill` / `restat` / `playlist migrate` print data,
  not sentences.** An index pass is `subject<TAB>members<TAB>added<TAB>stale<TAB>discs<TAB>ops`
  (the labels were previously glued into the TSV as `members=12 added=3`), and
  the summary counts are `label<TAB>value` rows like `tie stat`.
- **CLI chatter moved to stderr**: `tie import`'s `Uploading to …`, `scanning …`,
  `[3/10] … (N tracks)`, `N albums`, `no albums found` and `aborted`;
  `tie mount`'s `Mounted …`, `Unmounting` and unmount errors; `tie conf create`'s
  confirmation; `tie get`'s per-key error lines. stdout carries only the
  command's result.
- **Library code no longer writes to stdout or stderr.** `client` printed
  `Importing: …`, `tagging <hash>` (twice per file on the single-file path),
  `reconcile: versioning superseded …` and various warnings directly to the
  terminals, which no embedder could silence and which polluted
  `tie import | …`. Those messages now go through `TieClient.Logger` (silent by
  default) or the `TieClient.OnImport` callback. `client.PrintState` and
  `client.GetVideoHeight` are gone (neither had callers); `client.InitKey`
  panics on a decode failure instead of printing and returning nil.
- **`tie` exits 2 when the config failed to load.** The check that 31 commands
  carried themselves (`Error: Config not loaded`, exit 1) is now one `Before`
  hook on the command tree, and it reports `config not loaded` with exit 2 —
  the code for "the environment is wrong" rather than "the operation failed".
  `tie version` and `tie conf` still run without a config.
- **A paginated query that asks for no ordering answers in entry order.**
  Every page of a query used to resolve (a record read per match) and string-sort
  *all* the matches: paging a 20 000-match tag query by 1 000 read 20 000 records
  per page, and a 100k-item directory cost that per page. The store now collects
  the matches' association entries first, and when they do not fit in one page it
  orders them by entry id and resolves only the page — 20 000 matches paged by
  1 000: 10 ms / 4.3 MB / 132 000 allocations, now 2 ms / 1.3 MB / 10 400. Entry
  ids are stable, so pages never overlap, skip or repeat a match, but the order
  is by subject id rather than alphabetically: `tie query --limit N` over more
  than N matches now lists in insertion order. Ask for an order (`--sortby`, or
  `SortBy`/`SortByValue` in a query) and you get the old behaviour, resolving
  every match. A result that fits in one page keeps its alphabetical order.
- **`client.TieClient` addresses one collection; `tc.In(name)` picks which.**
  The per-call `collection string` argument is gone from `Verify`, `CheckIndex`,
  `RepairTree`, `RepairOrphans`, `ImportDir`, `ImportFile`, `ImportAlbums`,
  `WriteFile`, `WriteFileWithProgress`, `ListVersions`, `RestoreVersion`,
  `RepairNames`, `Tag`, `ResolveHosts` and the internal helpers, and so is the
  whole `*In` family (`QueryIn`, `GetIn`, `ExpandIn`, `SyncIn`, `NewBatchIn`,
  `ResolveHostIn`): the argument was honoured by only some of a method's internal
  calls, which is what split one import across two collections. Scope a client
  instead — `tie.In("music").Verify(false)` — and it cannot mix.
- **The triplestore client no longer replays writes, and it has a timeout.**
  `webservice.Client.Run` retried *every* request after a transport error, on the
  grounds that writes are idempotent — but an `Update` whose response was lost has
  already applied, so the replay failed with "Did not find ..." and the client
  reported an error for a write that succeeded. Only reads and `Sync` are replayed
  now. There is also a 60 s per-request timeout (a stalled server used to hang the
  CLI, the FUSE mount and tie-smb forever; `SetTimeout` changes it, streams are
  exempt), `RunContext`/`RunStreamContext` accept a caller context, `NewClient`
  returns an error instead of `nil` for a bad URL, and a non-2xx answer becomes a
  `*StatusError` (`errors.Is` works with `ErrUnauthorized`/`ErrForbidden`) instead
  of a JSON syntax error.
- **One filehost HTTP client: `io/fhclient`.** Three places implemented
  "HEAD a blob" and two implemented a ranged GET, each deciding on its own what
  a status code means (verify treated a 403 as "missing", repair printed the
  short hash, the media rescan accepted 206 while getlib rejected anything but
  200). `fhclient.Client` now owns `Stat`, `Get`, `GetContent`, `GetRange`, `Put`
  and `Version`, validates the content address before it reaches a URL, and
  `io/putlib`, `io/getlib`, the tiefs cache producer and the FUSE content read
  are built on it. `putlib.UploadFile`/`UploadMultipart` take the filehost client
  and the content address instead of a full upload URL.
- **Server configs with an empty password or a duplicate username are refused
  at start-up.** `auth.BuildStore` validates `[[Users]]` for both servers: an
  empty (or whitespace-only) password made an account authenticatable by anyone
  who knew the name, and a duplicate username used to be silently overridden by
  the last entry. `resolve` also never matches a blank configured password, even
  for a Store built directly.
- **The triplestore answers failures with real HTTP status codes.** An
  application error used to be `200 OK` with `Success:false`, an unknown request
  id was `200` with an empty body, and a request body of any size was accepted.
  Now: application errors are 4xx/5xx (400 bad name or bad JSON, 404 unknown
  request or absent collection, 500 internal) with the same JSON `ReplyStatus`
  body, an oversized body is 413 (`MaxRequestBytesMB` in the config, default
  256 MiB), and `ErrorToJsonString`'s fallback is valid JSON. The Go client is
  unaffected (it decodes the body regardless of status); scripts that ignored
  `Success` and trusted the status will now see failures.
- `go.mod` now requires Go 1.27.1 (pulled in by the smb libraries' toolchain
  requirement).

## [v0.6.0] - 2026-10-12

### Added

- **Media collections are first-class (`client/media.go`).** A shared
  vocabulary for media collections (albums, playlists, picture sets, and —
  vocabulary only for now — movies and TV series/seasons/episodes) and the
  *collection contract*: every member carries `(member, member-of, C)` (so a
  collection lists in one reverse query whatever its folder depth — the
  triplestore indexes `member-of` in reverse by default; **restart the
  triplestore** for existing data), and `C` carries a stable `added-at`
  (first import; unlike `tag-date` never rewritten) and `member-count`.
  Audio albums also get an album summary (`album-artist`, top `genre`s,
  `track-count`, `disc-count`, total `duration`; `album`/`artist`/`year`
  when the root lacks them, as multi-disc roots do) and disc subfolders are
  labeled `(uid, tie-type, disc)` + `disc <n>`. `ImportDir` and
  `ImportAlbums` index the collection they create (`IndexCollection`);
  `ImportFile` stamps `added-at`. Media value types are declared
  (`EnsureMediaSchema`).
- **More per-track metadata at import:** `genre` (multi-valued, split by
  `SplitGenres`), `composer`, `disc`, `disc-total`, `track-total` and a
  `meta-version` marker. `metadata.Media` gains `Genre`, `Composer`,
  `TrackTotal`; `ExtractMediaMetadataFrom(io.ReadSeeker)` reads a stream.
- **Playlists (`client/playlist.go`):** `tie-type playlist` subjects with an
  ordered `playlist-track` list and `member-of` edges — no fake parent
  edges. `CreatePlaylist`, `ReadPlaylist`, `ListPlaylists`,
  `SetPlaylistTracks`, `RenamePlaylist`, `DeletePlaylist`, and
  `MigrateLegacyPlaylists` for tie-audio's old audio-dir playlists.
- **Play history (`client/history.go`):** play events as subjects
  (`play-of`, `play-in`, `played-at`, `listened`, `outcome`, …) with ids
  derived from (source, seq), so re-delivery is idempotent; `RecordPlays`
  keeps `play-count`/`skip-count`/`first-played`/`last-played`/
  `last-skipped` denormalized on items and collections, `RecentPlays`
  lists newest first (server-side sort), `RecomputeStats` rebuilds the
  counters, `ClassifyPlay` is the complete/skip rule (> 30 s long and half
  or 4 min heard = complete; < 30 s or < 25 % = skip).
- **CLI:** `tie media index|backfill [--rescan]|restat|schema`,
  `tie history [--since 30d] [--skips]`,
  `tie playlist list|show|create|delete|migrate`. `backfill` brings data
  imported before the collection contract up to it; `--rescan` re-reads
  audio tags (ranged head fetches) for fields older imports never wrote.

## [v0.5.3] - 2026-09-16

### Added

- **Disc-aware album placement (`cd1`/`cd2` subdirectories).**
  `PlanAlbumImport` now routes each album member to a disc-aware destination
  below the album root: a **multi-disc** album (more than one disc number
  among its tracks, or a disc-total tag above 1) places every disc'd file at
  `cd<N>/…`, and a **single-disc** album drops disc-like directory levels so
  it sits flat at its root. The disc number comes from the track's
  DISCNUMBER tag when present (`metadata.Media` gains `Disc`/`DiscTotal`,
  populated by `ExtractMediaMetadata` and the planner's probe), falling back
  to a disc-like directory name (`CD1`, `Disc 2`, `Album (Disc 2)`) — many
  libraries carry the structure only in their layout. Members with no disc
  signal keep their legacy relative placement, and albums with no disc
  structure at all import exactly as before. A dir group with a disc
  structure converts to an explicit import (`AlbumGroup.Files` +
  `Sidecars` + `SubPaths`) so faithful mirrors normalize too without losing
  cover art; colliding destination subpaths surface as plan warnings.
- **`client.ValidateDestTemplate`** reports whether an `[ImportDest]`
  template string is renderable (unknown or unterminated `{variables}`), so
  UIs can reject a bad template before scanning a library.

### Fixed

- **`Expand`/`Get` no longer return an empty row for a fully-deleted
  subject.** A subject's association set outlives its last triple, so
  `ExpandKeys` used to emit a row with no attributes, making a deleted node
  look like it still existed (client `Get` now returns `ErrNotFound`).
- **tiedb: forward and reverse indexes could silently diverge.** Creating a
  subject's (or a directory's) association set was a Get-then-Put on the outer
  index map, so two concurrent inserters for a brand-new key both created a
  set and the second overwrote the first — dropping its entry from one index
  while the other index, whose key already existed, kept it. The parallel
  load workers hit this on **every server start**: on a 2M-triple file about
  18% of forward entries were lost per load, surfacing as "phantom" subjects
  that reverse queries (`tie-type`, `tag`) returned but `dump` never showed
  and `Delete` could not clear, and as children missing from a directory's
  reverse `parent` lookup although their forward edge existed. Index sets are
  now created atomically (`lockedTree.GetOrPut`); `Add` runs its exists-check
  and insert under the change lock, so two concurrent adds of one triple no
  longer write two on-disk records (the second of which resurrected a deleted
  triple at the next load); every record a query resolves is validated
  against the index entry that pointed at it (a stale cache line or reused
  slot is evicted, re-read, and dropped rather than served as another
  subject's triple); the writer frees a slot only after its tombstone is on
  disk; and `Delete` removes a reverse-only residue and succeeds, so a phantom
  can be cleared with an ordinary delete. `tiedb/indexconsistency_test.go`
  reproduces the load and concurrent-add races and pins the fixes. Load speed
  is unchanged; the heap grows only by the entries that were previously lost.

### Added

- **Server-side index check and repair: `CheckIndex` / `tie verify --index`.**
  `tiedb.Collection.CheckIndex` walks the forward and reverse indexes and
  reports every divergence (missing-reverse, reverse-only, position-mismatch,
  and with `Deep` misresolved positions whose on-disk record no longer
  matches); `Repair` fixes them in memory — no restart needed. Exposed as the
  `CheckIndex` request (write role: it blocks writers for the walk), wrapped by
  `TieClient.CheckIndex` (Go) and `check_index` (Python). Bare `tie verify`
  now runs the index check **before** the tree scan — the scan is seeded by
  reverse queries, so an inconsistent index made it report phantoms and miss
  children — and `--repair` fixes the index first so orphan re-homing never
  acts on a phantom. `--index` runs the index check alone; `--deep` validates
  every index position against its record (slow on a large collection).
- **`tie verify --fix`: the destructive fsck repairs, folded in from
  `scripts/repair`.** `client.RepairTree` plans (and with `Apply` executes)
  what `--repair` never touches: dangling parent refs are re-parented to the
  nearest live ancestor, ghost nodes (dir-typed, no path, no children, no
  tiedir-hash referrer, no blob) are deleted, files get missing
  size/media-type/tie-type/filename re-derived from their blob, and nameless
  leftovers or files whose blob is gone are deleted. `--fix` implies
  `--repair`; `--fix --dry-run` prints the plan and changes nothing; every
  applied mutation is journaled as TSV (`--journal`). The standalone
  `scripts/repair` tool is removed. Covered end to end by `TestRepairTree`.
- **Version reporting.** `tie version` prints the client build and the builds
  of the configured triplestore (new read-role `Version` request) and
  filehosts (`GET /-/version`); both servers log version, commit and
  toolchain at startup. `version.Get()` falls back to the module version or
  VCS commit Go embeds in build info, so a plain `go build` no longer reports
  `dev`.
- **Docs:** `docs/verify.md` gains the index-check section and documents
  `tie restore --drop` as the field remedy for a collection whose on-disk
  state is suspect; `docs/internals.md` now describes the current writer
  (producer-side slot allocation, tombstone-then-free, 10s sync ticker) and
  the index invariants.

## [v0.5.2] - 2026-09-13

### Added

- **Bulk album import: `tie import <dir-type> --albums <root>`.** A whole
  library root can now be imported in one run. The new planner
  (`client.PlanAlbumImport`) scans the tree — one open per file on a wide
  worker pool, so network-mounted libraries scan in minutes — clusters it into
  albums, renders each album's destination, and prints a review table with
  per-album warnings (`--dry-run`); `client.ImportAlbums` then imports group
  by group, stamping the dir-type on every album root. Grouping is selected
  with `--by`: `auto` (default) treats one audio-bearing directory as one
  album but splits directories whose files carry conflicting album tags and
  merges directories sharing one album identity (multi-disc sets, scattered
  rips); `dir` is strictly one directory = one album; `tags` clusters purely
  by album tags. Whole-directory groups import as faithful tree mirrors via
  the existing `ImportDir` (sidecars included, full reconcile semantics);
  merged/split/tag-clustered groups import their audio files only,
  preserving disc subdirectories, and are additive-only. Audio-member zips
  become single-file `audio-archive` groups (only zip members are peeked —
  rar/7z/iso listings would stream the whole archive). Warnings flag missing
  tags, mixed artists with no album-artist tag, destination collisions, and
  groups nested inside a whole-tree import.
- **`{albumartist}` destination-template variable and `album-artist` file
  triple.** `metadata.Media` gains `AlbumArtist` (the tag fork already read
  it); templates render the aggregated album artist, falling back to the
  artist, so compilations land under e.g. "Various Artists" instead of under
  whichever track artist dominates. The value is also written per file at
  import time alongside title/artist/album/year/track.
- **Per-collection value-type registry.** An advisory `value-types` registry
  entity lets a client declare how to read the values under a relation (int,
  float, bool, date, datetime, string is the default). Values stay plain
  strings; the registry is a hint for readers, never enforced on writes.
- **`TieClient.ResolveHosts(collection, explicit)`** — collection-aware
  filehost resolution for import: a collection's own `FileHosts` are honored
  instead of always falling back to the top-level `DefaultFileHosts`.

### Fixed

- **Import no longer aborts with bare EOF on empty files.** `GetTieType` read
  its 261-byte sniff window with a single `Read`, so a zero-byte file returned
  `io.EOF` unwrapped and aborted the whole import; the sniff now treats
  EOF/ErrUnexpectedEOF on a short read as "classify what exists".

## [v0.5.1] - 2026-09-03

### Added

- **Multi-row (hierarchical) table headers.** `InsertTableLevels`/`ReadTableLevels`
  store and return a table's header as row-major header rows, so a two-row header
  (`Temperature (20°C)` over `Replicate 1 | Replicate 2`) survives storage instead
  of having to be flattened by hand. A header keys every cell triple in its column,
  so the cell model is unchanged: the levels ride in one new `column-levels`
  relation, and each column's key is its non-empty levels joined by `\x1f`. The
  change is purely additive — a single-row header is stored exactly as
  `InsertTable` stores it, `ReadTable` still returns the flat keys, and a table
  written before the feature reads back as depth 1 — so no migration is needed.
  Header rows must be rectangular with merged parent cells already forward-filled;
  deciding where a merged cell ends is file-parsing work that belongs to the
  caller, not to storage. Mirrored in the Python client (`insert_table` accepts
  either form, plus `read_table_levels`), which gains its first table tests,
  including cross-client round trips against the Go client.
- **`ReadTableFull`** returns a table's column keys, its header rows, and its rows
  together in one round trip, for callers that need both header views at once — a
  GUI keys each cell by its column key while rendering the levels above it, and
  the two narrower readers can only serve that by reading the table twice.

### Fixed

- **The Go client tests and the Python e2e cross-client checks both ran against
  nothing.** `client.TestingConfig()` pointed at `:1161`/`:1162` (the systemd
  defaults) while `test-env` deliberately runs on `:2161`/`:2162`, so
  `requireServer` skipped every client test unless a *production* triplestore
  happened to be listening. In `test_e2e.py` the Go CLI was invoked with
  `-c config.toml`, but v0.5.0 swapped the flags (`-c` is `--collection`,
  `-C` is `--config`), so it resolved a collection named "config.toml", printed
  nothing, and the cross-client assertions compared against empty output.

- **tie-filehost example config: table sections moved to the bottom.** The
  commented `[[BlobPaths]]` block sat above `ReapInterval`/`Insecure`/cache and
  auth keys, so uncommenting it in place made TOML absorb every key below into
  the last store entry — silently ignoring e.g. `Insecure = true` (the server
  then demanded TLS certs) and `CachePath`. The example now keeps all plain
  `key = value` settings above the `[[Users]]`/`[[BlobPaths]]` sections, with a
  note explaining the ordering rule.

## [v0.5.0] - 2026-09-01

### Added

- **`tie stat` — human-readable info for a path or hash.** Reports type, size,
  and metadata for a virtual path or content hash; for directories it sums child
  sizes recursively from the `size` triples rather than walking blobs.
- **Query sort-by-attribute.** `QuerySpec` can sort matched keys by the value of
  a chosen attribute, ascending or descending, so clients get ordered results
  without a client-side sort pass.
- **`DeleteTable`** removes a table entity and all of its rows in one call,
  completing the table API (`InsertTable`/`ReadTable`). Mirrored in the Python
  client.
- **Audio duration at import.** Imports now extract track duration (via a fork
  of `dhowden/tag`) and, for imported directory nodes, aggregate `album`,
  `artist`, and `year` from their children onto the directory record.
- **Filehost content-type sniffing.** `tie-filehost` infers a blob's
  `Content-Type` from its leading magic bytes when serving it, while staying a
  pure content-addressed byte store (no format parsing beyond the sniff).
- **`tie verify` — a consistency check (fsck) for the virtual file tree.** Scans
  a whole collection and reports lost or incomplete nodes: orphaned
  directories/files (no `parent` edge, so unreachable from the root), dangling
  parent references, parent cycles, duplicate path claims, files missing core
  metadata, and — with `--check-blobs` — files whose content is absent from the
  filehost. Bare `verify` is read-only and exits non-zero when any problem is
  found, so it is cron-able. `verify --repair` re-homes only the orphans under
  `tie:/restored/<date>/` (one added `parent` edge each; all other metadata
  untouched) and re-scans so the exit code reflects the post-repair state; every
  other problem class is reported but never auto-fixed. A `tiedir` snapshot blob
  carries `tie-type: directory` but no `path`, so the scan partitions on the
  `path` triple and checks such blobs as files, not orphaned dirs. See
  docs/verify.md.
- **`HEAD /{hash}` on tie-filehost** — a cheap blob-existence check backing
  `verify --check-blobs`: 200 with the blob's `Content-Length` when present,
  404 when absent, 400 for a malformed hash. It stats the primary store
  (`BlobPath`) directly, so it never copies into the read cache and transfers no
  body — one filesystem stat per hash for a full-store sweep.

### Changed

- **Multi-collection client and multi-store filehost.** One client config can
  now bind several collections via `[Collections.<name>]` entries (each may
  override `Namespace`, `Collection`, `TripleStoreURL`, credentials, and
  `FileHosts`), with `DefaultCollection` selecting the one used when none is
  named; a flat config with no `[Collections]` is normalized into a single
  synthesized entry, so old configs keep working. On the server, `tie-filehost`
  gained `[[BlobPaths]]` to run several physical stores in one process: uploads
  route to a store by the `Tie-Store` header, dedup and retention are per-store,
  and the expired-blob reaper computes directory protection globally so a parent
  blob in one store shields children in another. The single-store `BlobPath` key
  is retained as a deprecated form.
  - **CLI flag swap:** `-c`/`--collection` now selects the collection and
    `-C`/`--config` selects the config file (previously reversed). `-C` also
    loads the config from an explicit path.
- **Renamed the `tie-daemon` server to `tie-triplestore`.** The binary,
  `cmd/` directory, config file (`tie-triplestore.toml`), and service units
  (`tie-triplestore.service`, `openrc/tie-triplestore`) all follow the new name,
  which describes what the process *is* (the HTTP triple-store server) and mirrors
  its sibling `tie-filehost`. The client config key `DaemonURL` is renamed to
  **`TripleStoreURL`**; the older `Webservice` key is still honored as a
  deprecated alias, but the short-lived `DaemonURL` key is removed. Update any
  service files, config keys, and the `TIE_TRIPLESTORE_DB` backup env var
  accordingly.
- **Module path migrated** from sourcehut to `github.com/uidbz/tie`, and the
  `conf` configuration dependency switched to `github.com/uidbz/conf`. Update
  import paths and any `go get` references accordingly.

## [v0.4.3] - 2026-08-21

### Added

- **First-class table insert/read API.** `TieClient.InsertTable(uid, headers,
  rows)` and `ReadTable(uid)` store a rectangular grid of string cells as a table
  entity and read it back, so tabular data (Excel sheets, CSVs) no longer needs a
  hand-rolled triple encoding per script. Built purely on the existing
  Query/Set/Get/Expand/Batch primitives — no server changes. Column and row order
  are stored as ordinal-prefixed list values (the store returns a subject's
  multi-values sorted, not in insertion order). An empty uid mints a fresh one; a
  supplied uid replaces in place (idempotent re-import). Headers must be unique
  and none may be named `tie-type` (it would collide with the row type marker);
  either case is rejected with an error. Mirrored in the Python client
  (`insert_table`/`read_table`).
- **Pure-stdlib Python client and CLI** (`python/`), mirroring the Go
  `TieClient` facade (triples, queries, batches, files, tags, dirs, imports,
  versions, favorites, relations) with no third-party dependencies.
- **Favorite-tags API.** `RegisterFavorite`/`UnregisterFavorite`/`ListFavorites`
  mark tags as favorites via a `(favorite,"all",…)` registry.
- **Writable file path.** FUSE `Create` and edit-save now write blobs back
  through the filehost and tag them; superseded content is versioned into the
  `_prev` history collection.
- **Shell-completion command** exposed in `tie` help (`completion
  <bash|zsh|fish|pwsh>`).

### Changed

- **File version-history moved to an isolated `<Collection>_prev` collection**,
  powered by a new `version-of` default reverse relation; adds `tie versions
  list/restore`.
- **Virtual-path scheme switched from `file:` to `tie:`** for the internal
  tag/path tree (a private URI scheme, not RFC 8089 `file:`).
- **Imports survive large directories** by chunking oversized requests.

### Fixed

- **tiedb read-before-write race** that could silently drop triples.
- **FUSE 0-byte writes** on truncating opens and empty path-tree roots.
- **Duplicate-UID path handling** (with a `contrib` dedup script).

## [v0.4.2] - 2026-08-16

### Added

- **`tie tag` command group for tag management.** A new CLI command groups tag
  operations: `list` (registered tag names), `add <tag>` (register a name in the
  `(tags,"all",…)` registry without needing a file), `del <tag>` and
  `rename <old> <new>` (remove/rewrite a tag on every item and the registry,
  globally), `files <tag>` (items carrying a tag), `show <hash>` and
  `set <hash> [tags…]` (view/replace an item's tags), and `untagged
  [--type <tie-type>]` (see below). Because tags attach to a content hash,
  `del`/`rename`/`set` change the tag everywhere that content appears. Global
  rewrites are applied in chunked batches so a tag spanning a large store never
  builds one oversized request. Backed by new client methods `RegisterTag`,
  `DeleteTag`, `RenameTag`, and `UntaggedFiles`.

- **`MissingRelation` query predicate ("has no X").** `QuerySpec.MissingRelation`
  (wired through `api` and `tiedb.TagQuery`) keeps only matches that carry no
  triple under a named relation — the negation-of-existence the association
  algebra's `Exclude` cannot express (it removes a specific value, not the
  presence of a relation). It is resolved entirely server-side: after the normal
  Include/Exclude/Scope pass, only subjects whose forward index lacks the relation
  survive, via per-subject forward point-lookups (`AssociationSet.HasRelation`).
  Cost is O(candidates) lookups with O(result) memory — no full-collection scan
  and no client-side download. `tie tag untagged` uses it with
  `MissingRelation="tag"` scoped to a `tie-type` to list files/directories that
  carry a tie-type but no tag; any client (e.g. an image viewer) can pass the
  field on an ordinary query to page untagged items server-side.

- **Read/read-write user roles and filehost authentication.** Both `tie-daemon`
  and `tie-filehost` now share a role-based access model (new `auth` package):
  users are `read` (queries / downloads) or `write` (full access). `[[Users]]`
  gained a `Role` field (defaults to `write`, so existing configs are
  unaffected), and a new `AnonymousAccess` key (`"none"` | `"read"` | `"write"`)
  sets what an unauthenticated request may do.
  - `tie-filehost` had **no authentication** before; it is now opt-in and
    **defaults to fully open** (`AnonymousAccess = "write"`) so anonymous uploads
    keep working. Set `"read"` to require a write user for uploads (downloads
    stay open) or `"none"` to require auth for everything, and add `[[Users]]`.
  - `tie-daemon` continues to default to always-authenticated
    (`AnonymousAccess = "none"`); its request set is now classified read vs write
    and gated per role.
  - Rejections return `401` for missing/invalid credentials and `403` for a valid
    user whose role is too low. Passwords stay plaintext in config, but the wire
    comparison is now constant-time.
  - Client configs may set `Username`/`Password` per `[FileHosts.<name>]`; the
    credentials are sent as HTTP Basic Auth on every upload and download.

## [v0.4.1] - 2026-08-06

### Added

- **Faceted tag refinement (`CoTagsForQuery`).** A new daemon endpoint
  (`POST /CoTags`) and matching client methods return all unique tags carried by
  entries that match a given AND/NOT/scope tag query. This is the "what can I
  narrow by next?" query: given the user's current filter (e.g. `tree,nature`),
  it answers which further tags (e.g. `2026,norway,sunset`) exist on the
  matching set — without transferring full file rows. Use
  `TieClient.CoTagsForQueryExcludingInput` to strip the input tags from the
  result, or `CoTagsForQuery` to include them.

- **Versioned re-import.** Re-importing a directory tree is now a true sync:
  when a file's content changes (a new hash under the same name) or a file is
  renamed/deleted on disk, its superseded content is moved into a per-file
  `<filename>_prev` history directory instead of lingering as a stale duplicate.
  A new client-config `PrevVersions` (default 3) bounds how many versions are
  kept per file, oldest dropped first; `0` disables history and deletes the old
  edge outright (garbage-collecting content no longer referenced anywhere).
  Reconciliation keys on the content hash, so shared content (the same hash in
  another directory) is never disturbed.
- **File modification times in the `--db` mount.** Files now report their import
  date as `mtime`, surfaced from the `tag-date` triple.
- **LRU blob cache for tie-filehost.** When `CachePath` is set in the filehost
  TOML config, blobs are copied from `BlobPath` (slow storage) into `CachePath`
  (fast storage, e.g. SSD or tmpfs) on first access and served from there
  afterward. Concurrent requests for the same hash coalesce on a per-entry ready
  channel (single copy), and LRU eviction enforces the `CacheSizeGB` budget;
  both download handlers fall back to `BlobPath` on any cache error.
- **`restore --drop`.** The CLI `restore` command gains a `--drop` flag that
  drops the target collection before restoring, so the backup's data replaces
  the collection entirely rather than merging into it. Backed by a new
  end-to-end `Drop` request (`TieTree.DropCollection` /
  `TieClient.DropCollection`).

### Changed

- **Flat-`Row` client API.** Queries and lookups now return flat, ordered
  `client.Row`s (`{key, attributes: {relation -> []value}}`) — the same JSON
  shape a non-Go client parses. The client surface is `Get` (one key's
  attributes), `Query` (tag/association search with ordering and
  `Offset`/`Limit` pagination), `Expand` (many keys in one round trip), and
  `Set` (replace a relation's values in one op). This replaces the old
  `Get(key, GetOptions)` / `SimpleGet` triple-set API. The single-value row
  helper `RowOne` is gone; use `RowValues`/`RowFirst`.
- **`tag-date` is single-valued and microsecond-precision.** Re-tagging a hash
  no longer accumulates multiple `tag-date` values; it records only the last
  import time. The finer precision keeps version retention ordered correctly for
  re-imports within the same second. Legacy second-resolution values still parse.
- **filehost config key `DbPath` renamed to `BlobPath`.** The filehost's blob
  storage path is now `BlobPath` in the TOML config, disambiguating it from the
  daemon's (unchanged) `DbPath`. Existing filehost configs must rename the key.
- **`make install` installs only the client.** The rootless common case,
  `make install`, now installs just the `tie` client into `GOBIN`. The full
  server install (client + daemon + filehost + system services) moves to
  `make install-server`.
- **`-c` config name accepts an omitted `.toml` extension.** `tie -c myconf`
  now resolves to `myconf.toml`; the extension is appended when absent in both
  load and save paths.

## [v0.4.0] - 2026-07-24

The largest release so far: a hardened, crash-safe write path in tiedb, a
concurrent daemon, a writable FUSE tag tree with a disk-backed read cache, and a
reworked CLI. All three binaries now report a build version (`tie --version`,
`tie-daemon -version`, `tie-filehost -version`).

### Added

- **Embedded version string.** All binaries report their build version,
  injected from the git tag via `make build` / `make release`.
- **`mount --db` is now writable.** Rename and mkdir are supported, plus a live
  `/tags` tree; config-saved queries surface as `query/` directories, and each
  directory carries an editable tie-type via `.type` backed by a
  `/query/types` registry.
- **Disk-backed single-flight read cache** for FUSE, with an LRU `--cache`
  budget and opt-in `--verify` for byte verification against the content
  address (off by default for trusted filehosts).
- **Structured logging (`tielog`)**: JSON to a log file plus pretty stderr.
- **Per-collection `ReverseRelations` overrides** in the daemon TOML config.
- **Per-blob retention and ownership** on tie-filehost, TOML-configured, with an
  expired-blob reaper.
- **Media database workflow**: media-typed queries and relations,
  config-driven, metadata-driven import placement, and server-side media-type
  scope intersection in tag queries.
- **`tie dump --file`** to export directly from a local `.tie` file.
- **Upload/download progress bars.**
- **`QueryTags` API** and lazy association sub-trees in tiedb.
- **contrib**: service installers (systemd/OpenRC), a combined Docker image, and
  a filehost/daemon storage-layout + backup guide with scripts.

### Changed

- **CLI migrated to urfave/cli v3** with shell completion, real usage/description
  text, and `import` reshaped into readable dir-type subcommands.
- **`tie upload`/`download`** replace the standalone `tie-upload`/`tie-download`
  binaries; there is no `put`.
- **Daemon serves requests concurrently** instead of through a single
  serializing worker.
- **Webservice uses stdlib `net/http`** with TOML-based access management
  (replacing the external UID service and account-creation flow).
- **`dump` streams as NDJSON** with proper TSV quoting.
- **tiedb internals migrated to gods v2 generics**; the outer index is sharded
  into a 16-way locked map, and the association subtree uses a size-tiered store.
  Content hashes are stored as whole-value entries via an opt-in blob policy;
  reverse-association indexing is opt-in per relation.
- **Client is config-driven**: TLS via a `FileHost` struct, an
  `Upload`/`Download` facade, local UUIDv7 instead of an external UID service,
  and collection passed per-import.
- **Build system**: root shell scripts replaced by a `Makefile` (documented in
  the README); `make release VERSION=<tag>` tags and pushes.
- **tie-filehost** reduced hash sharding from 4 levels to 2 and dropped
  thumbnail generation; it stays a pure content-addressed byte store.

### Fixed

- **tiedb write path hardened**: fixed a delete-loss race in the writer
  goroutine, replaced the capped `freespace` channel with an uncapped
  mutex-guarded slice (so the file no longer grows while holes exist), and added
  graceful shutdown that drains in-flight handlers before closing the DB.
- **Bulk-load memory** in the association index; memory-mode correctness, a
  triple cache, and sorted pagination.
- **Untrusted-filehost transfers** in the download path are now hardened.

### Removed

- The `tie-handle` command and its orphaned getlib driver.
- The `certmagic` dependency (filehost), the `gods` v1 dependency, and dead
  code across client/getlib.

[v0.7.2]: https://github.com/uidbz/tie/releases/tag/v0.7.2
[v0.7.1]: https://github.com/uidbz/tie/releases/tag/v0.7.1
[v0.7.0]: https://github.com/uidbz/tie/releases/tag/v0.7.0
[v0.4.3]: https://github.com/uidbz/tie/releases/tag/v0.4.3
[v0.4.0]: https://github.com/uidbz/tie/releases/tag/v0.4.0

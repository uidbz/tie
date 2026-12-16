# ADR 0003: Filehost disk pooling, integrity and backup — without growing the filehost

- Status: Accepted (disks, retention log, scrub, drain, admin stats and the
  backup scheduling are implemented; the tie-browser admin scene is future work
  in tie-gui)
- Supersedes, as the recommendation for several mismatched disks: the "pool
  underneath one root" rule in
  [`filehost-storage-and-backup.md`](../filehost-storage-and-backup.md), which
  stays documented as an alternative.
- Operator guide: [`filehost-admin.md`](../filehost-admin.md)

## Context

A filehost with several disks had to pool them below itself (a BTRFS pool or
LVM), and backup was a set of external scripts. That meant:

- adding a disk was a filesystem operation whose difficulty depended on the
  platform;
- with `-d single` or a linear LV, one dead disk could leave the whole
  filesystem hard to mount, though most blobs were intact elsewhere;
- nothing in tie could say how full each disk was, or whether the last backup
  had run;
- nothing ever checked stored bytes, so bit rot went unnoticed — and was then
  copied faithfully into the backup.

The goal is a self-contained tie ecosystem in which adding storage and keeping
it safe is easy. The constraint is just as important: **the filehost is a
"dumb" content-addressed byte store**, simple to reason about, doing one thing
well. A first draft of this ADR put a backup scheduler, persistent jobs, a
config-rewriting API, an embedded admin UI and a metadata disk with recovery
copies inside the filehost. That draft was rejected for that reason; this
record is the design that replaced it.

The store's shape makes the job small. Blobs are **immutable and
content-addressed** (`PathFromHash` → `<xx>/<yy>/<hash>`): written once, read,
maybe deleted by the reaper, never renamed or edited in place, and their
location carries no meaning beyond their hash. Most of what makes a general
union filesystem such as [mergerfs](https://github.com/trapexit/mergerfs) hard —
renames across branches, hardlinks, path-preserving placement, partial writes —
does not arise.

## The rule

The filehost holds the **mechanisms that need its own state or its own lock**:
placing a blob (decided before the first byte is staged), serving it, reaping
it, re-verifying it, and reporting all of that read-only. **Everything that
schedules or orchestrates runs outside** — as a command, a timer, or another
program over the HTTP API.

| Concern | Where it lives |
|---|---|
| Placement across disks | filehost (at write time) |
| Lookup across disks | filehost |
| Reaping | filehost (unchanged, plus the pauses below) |
| Scrub: re-hash, quarantine | filehost (it is the store checking its own bytes; cheap only on the box) |
| Read-only state: `/-/admin/stats` | filehost |
| Initializing a disk | `tie-filehost init-branch` (a one-off command) |
| Retiring a disk | `tie-filehost drain` (a foreground command) |
| Backup | `tie sync-blobs` on the backup host, from a systemd timer, an OpenRC supervised loop, or cron (`contrib/backup/tie-blobsync.sh`) |
| Healing rot or a lost disk | `tie sync-blobs` from the backup back to the primary |
| Alerting | `tie filehost status` exit codes, from cron |
| Config changes | a hand edit and a restart — the filehost never writes its config |
| Admin UI | a tie-browser scene in tie-gui, reading `/-/admin/stats` |

## Decisions

### 1. Branches under stores

`[[BlobPaths]]` stays the logical store (retention, `Tie-Store` routing,
dedup). It either names one `Path`, as before, or lists
`[[BlobPaths.Branches]]` (`Path`, `ID`, `Mode` = `rw`|`nc`|`ro`,
`MinFreeSpace`) with a `Policy`. Mapping disks to stores instead was rejected:
clients would choose disks, dedup would split across them, and removing a disk
would remove a store.

- Lookup and dedup check every online branch; `claimExisting` still holds the
  retention lock across "is it on disk?" and "record its retention". N stats
  per lookup beat an in-memory location index for a handful of disks (memory
  over speed, as elsewhere in tie).
- The branch is chosen before staging, because `putBlob` stages inside the
  destination shard directory so the final link never crosses filesystems.
  The declared `Content-Length` is checked against each candidate's
  `MinFreeSpace`; a chunked upload goes to the branch with the most free bytes.
  No room anywhere answers 507.
- Policies are deliberately few: `pfrd` (default; random, weighted by **free
  fraction**, so mismatched disks fill to the same percentage), `mfs` (most
  free bytes), `ff` (fill in order, so idle disks can spin down). mergerfs's
  path-preserving policies are meaningless when a path carries no locality.
- The reaper's mark phase is global, as before; the sweep removes every copy
  of an expired blob, and leaves a blob with a copy on an `ro` branch for later.

### 2. Each disk carries its own records

The retention index and the directory-manifest index live **on the branch that
holds the blobs they describe**. A separate metadata location (an earlier
`MetaPath` design) was rejected: it is a single point of loss, which then needs
recovery copies and a restore path — machinery a byte store should not have.
With records on their disk, losing a disk loses exactly its blobs and their
records, and nothing describing any other disk.

A record follows its blob: on every write and every compaction the server
checks that the recorded branch still holds the blob and otherwise writes to
the one that does. A record whose blob is on no online branch (quarantined,
awaiting healing) stays where it was.

### 3. The retention index is an append-only log

The old index was one JSON file per store, rewritten in full on every upload
that carried a retention — a cost that grew with the store. It is now
`.tie-retention.log` per branch: one JSON object per line, last line wins, a
tombstone line forgets an entry; compacted at start-up and after each sweep. A
crash tears at most the last line, which the loader skips. An embedded tie
database was considered and rejected as too much engine (writer goroutine,
record layout, load-time index rebuild) for a small `hash → expiry` map that
the reaper needs in memory anyway; the log is the same pattern the dir index
already used. The old file is migrated once and kept as `.migrated`.

The in-memory index stays one map and one mutex per store, so the existing
reaper/upload race protections are unchanged.

### 4. Disk identity is explicit

Each branch carries `.tie-branch` (ID, store); the ID must be in the config;
`tie-filehost init-branch` writes the file and prints the entry. A configured
branch without its file — what an unmounted disk's empty mount point looks
like — is **offline**: never read, written or swept. The server never
initializes a disk itself; an earlier design had it keep a registry to tell new
disks from unmounted ones, which was more server state for a decision the
operator makes once. The single-`Path` form keeps working with no ID.

### 5. The reaper pauses when it cannot see everything

While any branch is offline, or a quarantined directory manifest is unhealed,
the reaper does not sweep. A manifest it cannot read cannot protect its
children, and sweeping then deletes blobs a live directory still lists. Pausing
costs only disk space. Both conditions are reported by `/-/admin/stats` and
make `tie filehost status` exit 1, so a paused reaper is never silent.

### 6. Scrub in the filehost; healing outside it

The scrub re-hashes every blob at a capped rate (`ScrubInterval`,
`ScrubBandwidthMB`; off by default), resumes across restarts, and moves a blob
whose bytes do not match its name to `<branch>/.quarantine/`, under the
retention lock. It then reads as missing, never as corrupt bytes. It lives in
the filehost because checking from outside means downloading the whole store.
Healing is plain replication from the backup — no new mechanism — and since
every upload re-verifies its hash, rot is refused at every hop: the backup never
receives it, and a heal cannot reintroduce it. `tie sync-blobs` skips such a
blob (and one reaped mid-run) instead of stalling the run on it.

### 7. Backup pulls, from the backup host

The backup filehost pulls from the primary with a read-role account, so the
primary holds no credentials that could damage the backup; `sync-blobs` never
deletes, so the backup is an archive by construction. Scheduling is the
operating system's: a systemd service + timer, or — OpenRC has no timers — a
`supervise-daemon`-run loop, or cron. A scheduler inside the filehost was
rejected.

### 8. A read-only admin API, an `admin` role

`GET /-/admin/stats` reports per store and branch: mode, online state, space,
approximate blob counts (a periodic walk, adjusted by uploads and sweeps),
scrub progress, quarantine counts, the reaper's last pass and what holds it,
and the read cache. It needs `RoleAdmin` (above `write`; never anonymous), since
it reveals disk paths. It changes nothing. Mutating admin routes, jobs that
survive restarts and a server that rewrites its own TOML were all rejected: a
disk change is an edit and a restart.

### 9. The UI is a client

The admin UI is a tie-browser scene (tie-gui) reading the stats API, not a web
app embedded in the filehost. That keeps the filehost free of UI assets and
lets the UI evolve on its own schedule.

## Consequences

- New config: `Branches` (`Path`, `ID`, `Mode`, `MinFreeSpace`), `Policy`,
  `ScrubInterval`, `ScrubBandwidthMB`, `UsageScanInterval`, and the `admin`
  role. The single-`Path` form stays valid.
- On-disk changes per branch: `.tie-branch`, `.tie-retention.log` (replacing
  `.tie-retention.json`, migrated), `.tie-scrub.json`, `.quarantine/`. The blob
  layout inside a branch is unchanged, so an existing store directory is a
  branch.
- No wire change for existing clients. New: `GET /-/admin/stats`, 507 on a full
  store.
- Lookups cost one stat per branch instead of one.
- `tie sync-blobs` completes past a bad blob and exits 1 rather than stopping.
- No local redundancy is added: a dead disk's blobs come from the backup. A
  per-store "keep two copies" placement would fit the branch model and is the
  natural next step if that is ever needed.

## Future work

- The tie-browser admin scene (tie-gui), on `/-/admin/stats`.
- Optional `Copies = 2` placement per store.
- A triplestore self-backup (`tie dump` into the filehost on a timer) so one
  backup path carries metadata and bytes.

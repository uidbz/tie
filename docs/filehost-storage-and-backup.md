# Running tie-filehost: disk layout and backup

This guide covers how to lay out storage for a `tie-filehost` deployment and how
to back it up, plus a companion section on backing up the `tie-triplestore`
triple-store. It is written for a production host, not the `test-env` sandbox.
Day-to-day disk operations (adding and retiring disks, the scrub, the admin
API, `tie filehost status`) are in [filehost-admin.md](filehost-admin.md).

Two facts about the filehost drive everything here:

- **Blobs are immutable and content-addressed.** A blob's path is derived from a
  HighwayHash of its bytes (`cmd/tie-filehost/main.go`, `PathFromHash`). The same
  content always lands at the same path, and a path's contents never change. So a
  backup only ever gains new blobs and (if the reaper runs) loses expired ones —
  it never has to reconcile in-place edits — and any copy can be checked against
  its own name.
- **Inside a directory, blobs are sharded by count, not by data.** Every blob
  lives as `<xx>/<yy>/<hash>` — two levels of 2-hex directories, up to 256×256
  leaf dirs. The prefix comes from the content hash, so blobs distribute
  roughly uniformly *by object count* across shards, regardless of their size.

## Disk layout

There are three good layouts. Pick by what you want a dead disk to cost.

| Layout | A dead disk costs | Use when |
|---|---|---|
| One filesystem (single disk, RAID, cloud volume) | nothing (RAID) / everything (single disk) | you want redundancy below the filehost |
| Filehost branches: one directory per disk | exactly the blobs on that disk | mismatched disks, easy growth, a backup to heal from |
| BTRFS or LVM pool, `-d single` | the blobs on it, and a hard-to-mount filesystem | you already run one |

### Filehost branches (recommended for several mismatched disks)

Give each disk its own filesystem and list them as branches of one store; the
filehost places each new blob on one of them by policy and finds it on any of
them later:

```toml
[[BlobPaths]]
Name = "default"
Policy = "pfrd"   # random, weighted by free fraction; or "mfs", "ff"

  [[BlobPaths.Branches]]
  Path = "/mnt/disk1/blobs"
  ID   = "<from tie-filehost init-branch>"

  [[BlobPaths.Branches]]
  Path = "/mnt/disk2/blobs"
  ID   = "<from tie-filehost init-branch>"
```

- **Failure is contained.** Each disk is an independent filesystem carrying its
  own blobs and their records (retention log, directory index). Losing one
  loses exactly what was on it; the rest keeps serving.
- **Growing is a config edit.** Initialize the new disk with `tie-filehost
  init-branch`, add the entry, restart. Retiring one is `Mode = "nc"`,
  `tie-filehost drain`, restart, remove.
- **An unmounted disk is detected,** not written into: each branch carries an
  identity file whose ID is in the config, and a branch without it is offline
  (the reaper pauses until it is back).
- **Idle disks can sleep** with `Policy = "ff"`, which fills disks in order.
- **No local redundancy.** A dead disk's blobs come back from the backup (below);
  if that is not enough, put RAID or BTRFS `raid1` under a branch.

See [filehost-admin.md](filehost-admin.md) for the whole procedure and
[ADR 0003](adr/0003-filehost-pooling-admin-backup.md) for the design.

### Don't bind-mount shard ranges

A tempting layout is to mount shard prefixes onto different disks
(`00,01→disk1`, `03,04→disk2`, …). Avoid it — branches do this properly:

- Disks of different sizes force you to hand-tune which prefixes go where, and
  re-tune whenever one fills. Blobs distribute by *count*, not size, so an even
  prefix split does not mean an even byte split.
- The upload path creates shard directories on demand and the reaper's
  `pruneShardDirs` *removes* now-empty ones. A shard dir that is actually a
  mountpoint turns those routine operations into failure cases.
- It is 256 mount decisions to babysit for a problem the filehost now solves.

### One filesystem: BTRFS pool

On BTRFS, the filesystem can pool mismatched disks and you point one `Path` at
the mount:

```bash
# New pool across three odd-sized disks:
mkfs.btrfs -d single -m raid1 /dev/sdb /dev/sdc /dev/sdd
mount /dev/sdb /mnt/filehost     # any member device mounts the whole pool

# Or grow an existing pool later:
btrfs device add /dev/sdX /mnt/filehost
btrfs balance start /mnt/filehost
```

- `-d single` uses the **full summed capacity** of the disks and spreads data
  chunks across them automatically. `-m raid1` keeps two copies of *metadata*
  (cheap) so a single-disk metadata corruption doesn't sink the whole FS.
- Tradeoff: with `-d single`, losing one disk loses the blobs stored on it, and
  the degraded filesystem has to be mounted by hand to get at the rest.
  Filehost branches give the same capacity without that. For local redundancy,
  use `-d raid1` — it tolerates one disk death and handles mixed sizes fine as
  long as the largest disk ≤ sum of the rest, at the cost of ~half usable
  capacity.

### One filesystem without BTRFS

1. **Single large disk / hardware or mdadm RAID.** Simplest: put `Path` on one
   filesystem and let RAID (or the cloud provider's block store) handle disk
   failure. Nothing filehost-specific to configure.
2. **LVM to pool mismatched disks.** Gives one big filesystem:

   ```bash
   pvcreate /dev/sdb /dev/sdc /dev/sdd
   vgcreate filehost /dev/sdb /dev/sdc /dev/sdd
   lvcreate -l 100%FREE -n blobs filehost
   mkfs.ext4 /dev/filehost/blobs
   mount /dev/filehost/blobs /mnt/filehost
   ```

   Grow later with `vgextend` + `lvextend -r`. A linear LV across disks fails as
   a whole when one disk dies; prefer filehost branches for this case.

## Integrity: the scrub

Content addressing makes bit rot detectable: a blob's bytes must hash to its
name. With `ScrubInterval` set (e.g. `"720h"`), the filehost re-reads every blob
at a capped rate and moves any that fail to `.quarantine/` on its disk, where it
reads as missing rather than as bad bytes. Healing is the backup run the other
way (below). The scrub is off by default — a first pass reads the whole store —
and is described in full in [filehost-admin.md](filehost-admin.md#scrub-finding-bit-rot).

## Backup

### Recommended: pull into a second filehost

Run a second `tie-filehost` on the backup host and let **it pull** from the
primary with `tie sync-blobs`, on a schedule:

- **The primary holds no credentials for the backup.** The backup uses a
  read-role account on the primary; a broken or compromised primary cannot
  delete or overwrite what has been backed up.
- **It is an archive.** `sync-blobs` never deletes, so blobs the primary's
  reaper removes stay on the backup. Give the backup store its own retention
  policy (`DefaultRetention`, `ReapInterval`) if it should expire things too;
  expiries are carried over, permanent blobs stay permanent.
- **Rot never propagates.** Every blob the backup receives is re-hashed against
  its address; a blob that rotted on the primary is refused and named in the
  output, and the rest of the run still lands.
- **It heals the primary.** Run it the other way — `--from <backup> --to
  <primary>` — and every blob the primary lacks (quarantined by its scrub, or on
  a dead disk) is copied back, re-verified.
- **It works on any layout**, branches or not, and needs no SSH, rsync or
  filesystem snapshots. Only blobs the backup lacks are transferred.

`contrib/backup/tie-blobsync.sh` wraps it: it reads `/etc/tie/blobsync.conf`
(see `contrib/backup/blobsync.conf.example`; mode 0600, it holds passwords),
syncs each configured store, and writes the last run's time, exit code and
summary to a status file. `contrib/install.sh` installs it (and its service
files) on every host and enables it on none.

On the **backup host**:

```bash
# systemd: a oneshot service and a timer (every six hours, catches up after downtime)
systemctl enable --now tie-blobsync.timer
systemctl list-timers tie-blobsync.timer
journalctl -u tie-blobsync

# OpenRC (no timers): a supervised loop, TIE_SYNC_INTERVAL between runs
rc-update add tie-blobsync default && rc-service tie-blobsync start

# or plain cron, on any init (as the tie user):
30 */6 * * *  /usr/local/lib/tie/tie-blobsync.sh >>/var/log/tie/tie-blobsync.log 2>&1
```

Exit status of a run (the timer's, or cron's mail): **0** everything copied,
**1** some blobs skipped (rotten or reaped at the source — named on stderr),
**4** a filehost unreachable or refusing. Watch the backup with
`tie filehost status` against both filehosts as well.

Retention is carried across; owner tokens are not (they are secrets the source
never reveals), so an owned entry arrives unowned.

### Alternatives: filesystem-level copies

These copy files rather than blobs, so they cannot check what they copy: a blob
that rotted on the primary is copied as is. Prefer the pull above; keep these
for setups that already rely on them.

#### BTRFS primary → BTRFS backup server: snapshot + send/receive

When both the primary and the backup server run BTRFS (one `Path`, not
branches), incremental `btrfs send | btrfs receive` ships only the blocks that
changed since the previous snapshot, without scanning the shard tree. Because
blobs are immutable, a read-only snapshot is always internally consistent; the
only transient file is an in-flight upload's temp file, which a snapshot may or
may not include — either way the committed blobs are intact.

Use `contrib/backup/btrfs-send-backup.sh`, from cron:

```cron
# Every night at 02:30, snapshot the filehost and send to the backup server.
30 2 * * *  /opt/tie/contrib/backup/btrfs-send-backup.sh >> /var/log/tie-backup.log 2>&1
```

#### rsync mirror

Mirror a store directory with `rsync` over SSH (`contrib/backup/rsync-backup.sh`).
New blobs are new files and existing blobs never change, so `--size-only` is
safe and skips per-file checksumming. With branches, run it once per branch
into a matching directory on the backup host.

#### The reaper and filesystem copies

`ReapInterval` defaults to `"1h"`. To see what a policy would do before letting
it run, set `ReapDryRun = true`: each pass runs the full mark phase and logs one
line per blob it *would* remove, touching nothing.

- **Backup mirrors the primary exactly** (disaster recovery only): let deletions
  propagate. `btrfs send` carries them; the rsync script uses `--delete`.
- **Backup retains everything the primary reaped** (archival): keep the received
  BTRFS snapshots, or drop `--delete` from rsync. (`sync-blobs` is archival by
  construction.)

### Optional hot standby

Having the *bytes* on the backup server is independent from being able to
*serve* them. A backup filehost fed by `sync-blobs` is already a running
filehost: point a client's `[FileHosts.*]` entry at it to read from it while the
primary is down. Keep failover a separate decision — the backup's job is
durability first.

### Replication primitives

The pull is built on two read-only endpoints, usable by any replicator:

- `GET /-/keys/{store}?cursor=<hash>&limit=<n>` — the store's blob hashes in
  ascending order (across all its branches), strictly after `cursor`;
  `{"store", "keys", "next"}`. `GET /-/keys` addresses the default store. Page
  with `next` until it is empty. The listing is a point-in-time walk: blobs
  written or reaped while paging may or may not appear, so run the diff
  periodically rather than once.
- `POST /-/has` with `{"hashes": [...]}` (up to 10000; store from the
  `Tie-Store` header, else the default) — `{"store", "present", "absent"}`.

Both need read access. `io/fhclient` exposes them as `Client.Keys` and
`Client.Has`, and `io/synclib` is the replicator `tie sync-blobs` runs.
Retention travels through `GET /retention/{hash}` on the source and the
upload's `Tie-Retention` header on the target.

## Triple-store (a separate backup concern)

The filehost holds the *bytes*; the `tie-triplestore` triple-store holds everything
*about* them — filenames, tags, the virtual directory tree, relations. Losing it
loses all of that even if every blob survives. Back it up separately.

The triplestore's on-disk model differs from the filehost's in a way that changes the
backup strategy:

- Its data lives under `DbPath` as `<namespace>/<collection>.tie` — one file per
  collection, made of fixed-width records the server **appends to and rewrites
  in place** (`tiedb/tietree.go`, `tiedb/filehandling.go`). These files are
  *mutable*, so the filehost's `rsync --size-only` shortcut is **not** safe here:
  a file's contents can change at record boundaries without a size delta.
- On load the server trims a partial trailing record left by a crash mid-write
  (`openDB` in `filehandling.go`), and it `Sync()`s on idle close. So a copy
  taken while the server runs is still *openable* — but not guaranteed to be a
  clean point-in-time image.

You have three options, in increasing order of guarantee:

1. **Logical dump (most portable).** `tie dump` emits the whole collection as
   TSV and `tie restore` reads it back; `test-env/backup.sh` wraps both. This is
   engine-independent — it survives on-disk-format changes and is trivial to
   inspect or diff — but it is a full logical export each run, not incremental.
   Best for periodic archival snapshots and for migrating between triplestore
   versions.
2. **File-level mirror while running.** `contrib/backup/triplestore-db-backup.sh`
   rsyncs `DbPath`. It deliberately does *not* use `--size-only`; it compares by
   mtime+size, or by full checksum with `TIE_DB_CHECKSUM=1`. Good enough for a DR
   copy given the crash-trimming behavior above, but the image is not strictly
   point-in-time.
3. **Filesystem snapshot (strongest, online).** If `DbPath` is on BTRFS or LVM,
   snapshot it and back up the snapshot — the snapshot is crash-consistent, and
   the server's partial-record trimming makes that consistent state loadable.
   This is the same approach the filehost uses; you can extend
   `btrfs-send-backup.sh` to a second subvolume for `DbPath`. For an offline,
   perfectly clean image, stop the server briefly and copy `DbPath`.

Recommendation: run the **logical dump** on a schedule for portability and
easy inspection, and additionally take a **filesystem snapshot** (or the
file-level mirror on non-snapshotting hosts) for fast full-state recovery.

```cron
# Nightly logical dump, kept alongside other backups.
0 3 * * *  cd /opt/tie/test-env && ./backup.sh dump /var/backups/tie/db-$(date -u +\%Y\%m\%d).tsv
# Nightly file-level mirror of DbPath to the backup host (non-snapshot hosts).
15 3 * * * /opt/tie/contrib/backup/triplestore-db-backup.sh >> /var/log/tie-db-backup.log 2>&1
```

Note `test-env/backup.sh` is wired to the sandbox's `config.toml`; on a
production host, run `tie -C /etc/tie/... dump` directly (or adapt the script's
paths) rather than using the test-env wrapper as-is.

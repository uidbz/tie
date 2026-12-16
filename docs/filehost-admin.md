# Running tie-filehost: disks, integrity and the admin API

This is the operator's reference for a `tie-filehost` that spreads its stores
over several disks: how to add, inspect and retire disks, how bit rot is found
and healed, and what the read-only admin API reports. Backup is covered in
[filehost-storage-and-backup.md](filehost-storage-and-backup.md); the design
and its reasoning in [ADR 0003](adr/0003-filehost-pooling-admin-backup.md).

The filehost stays a content-addressed byte store. It places, serves, reaps and
re-verifies bytes, and reports on them. Everything that orchestrates — backup
schedules, healing, retiring a disk, alerting, a GUI — runs outside it, as a
command or a separate program.

## Concepts

- **Store**: a `[[BlobPaths]]` entry. The unit clients see: uploads choose one
  with the `Tie-Store` header, and dedup, retention and `DefaultRetention` are
  per store.
- **Branch**: one directory a store keeps blobs in, usually one per disk.
  Inside a branch the layout is the ordinary shard tree (`<xx>/<yy>/<hash>`),
  so an existing store directory is already a valid branch. A store has either
  one `Path` (one implicit branch: the original setup) or a list of
  `[[BlobPaths.Branches]]`.
- **Every branch carries the records of the blobs on it**: the retention log
  (`.tie-retention.log`) and the directory-manifest index (`.tie-dirs.txt`).
  There is no separate metadata disk to lose: losing a disk loses its blobs
  and their records, and nothing about any other disk.

Reserved files and directories at a branch root, all dot-named so they never
collide with the two-hex-digit shard directories:

| Name | What |
|---|---|
| `.tie-branch` | the branch identity (ID, store, creation time) |
| `.tie-retention.log` | append-only retention records for blobs on this branch |
| `.tie-retention.json.migrated` | the pre-log retention index, kept after migration |
| `.tie-dirs.txt` | which blobs on this branch are directory manifests |
| `.tie-scrub.json` | scrub progress |
| `.quarantine/` | blobs the scrub found corrupt |

## Disks (branches)

### Setting up a multi-disk store

Mount each disk, then initialize a directory on it as a branch of the store —
once, by hand:

```bash
tie-filehost init-branch -store media /mnt/disk1/blobs
```

It writes `/mnt/disk1/blobs/.tie-branch` and prints the config entry:

```toml
  [[BlobPaths.Branches]]
  Path = "/mnt/disk1/blobs"
  ID   = "3f9c0e…"
```

Paste it under the store:

```toml
[[BlobPaths]]
Name = "media"
Policy = "pfrd"

  [[BlobPaths.Branches]]
  Path = "/mnt/disk1/blobs"
  ID   = "3f9c0e…"
  MinFreeSpace = "50GB"

  [[BlobPaths.Branches]]
  Path = "/mnt/disk2/blobs"
  ID   = "a71d42…"
```

and restart the filehost. `init-branch` refuses a directory that already has an
identity, and warns when the directory is on the same filesystem as its parent
(a mount point with no disk mounted on it).

### Identity, and unmounted disks

The server never initializes a disk by itself. At start-up each configured
branch is checked:

| Found at the branch path | Result |
|---|---|
| `.tie-branch` for this store with the configured ID | **online** |
| `.tie-branch` for another store, or another ID | start-up refused (config error) |
| no `.tie-branch` | **offline** — this is what an unmounted disk looks like |
| no `ID` in the config | start-up refused; the message gives the ID to paste, or says to run `init-branch` |

An **offline** branch is never read, written or swept, and **while any branch is
offline the reaper does not sweep at all**. A directory manifest on the missing
disk cannot be read, so it cannot protect the blobs it lists, and sweeping then
would delete blobs a live directory still references. Expiry simply waits until
the disk is back. `tie filehost status` reports offline branches and exits 1.

The identity travels with the disk: remount it at another path, update `Path`,
and it comes back online under the same ID.

The single-`Path` form needs no ID: on first start it writes its own
`.tie-branch` and adopts it from then on, so an upgrade needs no config change.
It has no protection against an unmounted disk (it never had); use one
`[[BlobPaths.Branches]]` entry with an ID for that.

### Placement

A new blob is placed once, when it is uploaded, before its first byte is
written (the upload is staged on the destination disk, so the final link never
crosses filesystems). Candidates are the store's `rw`, online branches whose
free space would stay above their `MinFreeSpace`:

| `Policy` | Picks |
|---|---|
| `pfrd` (default) | random, weighted by each disk's **free fraction** (free/total): disks of different sizes fill to about the same percentage |
| `mfs` | the disk with the most free bytes |
| `ff` | the first listed disk with room: fills disks in order, so the rest can stay idle (and spun down) |

An upload without a `Content-Length` (chunked) goes to the disk with the most
free bytes, whatever the policy. With no disk able to take a blob the upload
answers **507 Insufficient Storage**.

`MinFreeSpace` takes a size (`"50GB"`, `"512MiB"`, `"1T"`, plain bytes; `KB`/`MB`
are decimal, `K`/`KiB`/`M`/`MiB` binary) or a percentage of the filesystem
(`"5%"`). Free space is what an unprivileged writer may use (statfs `Bavail`).

A blob is never moved by the server. Reads, `HEAD`, `/-/has`, `/-/keys` (merged
across disks), dedup checks and the reaper search every online branch.

### Modes

| `Mode` | New blobs | Reads | Deletes (reaper, drain) |
|---|---|---|---|
| `rw` (default) | yes | yes | yes |
| `nc` (no-create) | no | yes | yes |
| `ro` | no | yes | no — an expired blob on it is kept and retried later |

`nc` is the first step of retiring a disk. `ro` is for a disk you suspect: it is
still read, but nothing is changed on it.

### Adding a disk

`init-branch` it, add the entry, restart. New blobs start landing on it
according to the policy; existing blobs stay where they are (`pfrd` and `mfs`
steer new blobs toward the emptier disk, so stores even out over time).

### Retiring a disk: `tie-filehost drain`

```bash
# 1. stop new blobs landing on it: Mode = "nc" on its entry, then restart
# 2. move everything off it (safe while the filehost serves; re-runnable)
tie-filehost drain -config /etc/tie/tie-filehost.toml -store media -branch 3f9c0e…
# 3. restart once with the branch still listed
# 4. remove its [[BlobPaths.Branches]] entry and restart
```

Drain copies each blob to a disk the store's policy picks, re-hashes it on the
way, fsyncs and links it into place, and only then removes the source copy: the
blob is on some disk at every moment. A blob that no longer matches its address
is left where it is and reported (a drain never spreads rot; heal it first, see
below). `-dry-run` reports what would move and whether it fits. Exit status: 0
done, 1 something was left behind, 2 usage or config error.

Drain moves bytes only. The records are the server's: it writes each retention
record to the disk that holds the blob, checking that on every write and every
compaction, so records follow moved blobs at the next reaper sweep or start.
That is what step 3 is for — a restart with the old disk still listed moves its
records onto the disks that now hold the blobs. Skipping it loses the expiries
of drained blobs (they become permanent: kept, never deleted early).

Drain refuses an `rw` branch (new blobs would keep landing on it), an `ro` one
(its blobs may not be removed), an offline one, and a store with one branch.

### Losing a disk

A dead disk takes exactly its blobs and their records. The branch shows as
offline and the reaper pauses. To recover:

1. Find what is missing: `tie verify --check-blobs` lists files whose content
   the filehost no longer has.
2. Put a new disk in, `init-branch` it, and replace the dead entry (or remove it
   and rely on the remaining disks).
3. Heal from the backup: `tie sync-blobs --from <backup> --to <this filehost>`
   copies back every blob the backup has and this filehost lacks, with its
   expiry, re-verifying each on upload.

Without a backup there is no local redundancy to recover from; if you need
that, put a RAID or BTRFS `raid1` filesystem under a branch.

## Retention log

Retention (which blobs expire, when, and who may change that) is kept per
branch in `.tie-retention.log`: one JSON object per line, the last line for a
hash wins, and a line with `"d":true` forgets it.

```json
{"h":"<hash>","o":"<owner-token-hash>","e":1767225600,"u":1765843200}
{"h":"<hash>","d":true}
```

A change appends one line (fsynced); the log is compacted — rewritten with only
the live entries — at start-up and after each reaper sweep. A crash can tear
only the last line, which the loader skips. A blob with no record is permanent,
as before. An existing `.tie-retention.json` (the old single-file index,
rewritten in full on every upload) is read once, folded into the log, and
renamed to `.tie-retention.json.migrated`; delete it once you are happy.

## Scrub: finding bit rot

```toml
ScrubInterval = "720h"   # a pass a month; empty or "0" = off (the default)
ScrubBandwidthMB = 20    # read-rate cap in MB/s; negative = no cap
```

The scrub reads every blob on every online branch and checks it against its
content address, through a rate-limited reader so serving is not starved. A
pass walks each branch in hash order and saves its progress in `.tie-scrub.json`
every few hundred blobs, so a restart resumes it instead of starting over.
`ScrubInterval` counts from the start of one pass to the start of the next.

A blob whose bytes no longer hash to its name is moved, under the same lock the
upload path and the reaper use, to `<branch>/.quarantine/<hash>`:

- from then on it reads as **missing** (404), never as corrupt bytes;
- its retention record is kept, so a healed blob keeps its expiry;
- the filehost never deletes quarantined files — remove them once healed;
- while a quarantined blob is a **directory manifest** that has not been
  healed, the reaper does not sweep: its children have no protector until it is
  readable again.

A read error (as opposed to wrong bytes) leaves the blob in place and is
counted as `unreadable` in the stats.

**Healing** is replication from the backup, nothing more:

```bash
tie sync-blobs --from https://<backup>:1162 --to https://<this-filehost>:1162
```

A quarantined blob is missing here, so it is copied back; the upload
re-verifies its hash. Healing a manifest releases the reaper. Since the backup
also re-verifies everything it receives, rot on the primary never reaches it:
`sync-blobs` refuses the bad blob and names it.

## Admin API

`GET /-/admin/stats` — the admin role only (an account with `Role = "admin"`;
`AnonymousAccess` can never be `"admin"`). 401 without credentials, 403 for a
read or write account. Read-only: it reports state and changes nothing, and it
reads only memory plus one statfs per branch, so it is cheap to poll. Fields are
only ever added.

```json
{
  "server": "tie-filehost",
  "time": "2026-12-16T12:00:00Z",
  "stores": [{
    "name": "media", "default": true, "policy": "pfrd",
    "default_retention": "infinite",
    "retention_entries": 1204, "dir_blobs": 310, "dir_index_ready": true,
    "branches": [{
      "id": "3f9c0e…", "path": "/mnt/disk1/blobs", "mode": "rw",
      "online": true,
      "space_known": true, "total_bytes": 4000787030016,
      "free_bytes": 1200000000000, "free_fraction": 0.2999,
      "min_free_bytes": 50000000000, "min_free_space": "50000000000",
      "blobs": 182044, "blob_bytes": 2750000000000,
      "scanned_at": "2026-12-16T06:00:00Z",
      "quarantined": 0,
      "scrub": {"pass_started": "2026-12-01T00:00:00Z", "cursor": "7f…",
                "complete": false, "last_complete": "2026-11-01T09:12:00Z",
                "checked": 91022, "corrupt": 0, "unreadable": 0}
    }, {
      "id": "a71d42…", "path": "/mnt/disk2/blobs", "mode": "rw",
      "online": false, "offline_reason": "identity file missing (is the disk mounted?)",
      "space_known": false, "total_bytes": 0, "free_bytes": 0,
      "free_fraction": 0, "min_free_bytes": 0,
      "blobs": 0, "blob_bytes": 0, "quarantined": 0
    }]
  }],
  "reaper": {
    "enabled": true, "interval": "1h0m0s", "dry_run": false, "passes": 14,
    "last_start": "2026-12-16T11:00:00Z", "last_finish": "2026-12-16T11:00:02Z",
    "last_removed": 0, "last_kept": 0,
    "skipped_for": ["media:/mnt/disk2/blobs"]
  },
  "cache": {"max_bytes": 4294967296, "bytes": 3001000000, "entries": 812,
            "hits": 51022, "misses": 4410}
}
```

| Field | Meaning |
|---|---|
| `branches[].blobs`, `blob_bytes` | from a walk of the branch at start-up and every `UsageScanInterval` (default 6h), adjusted by uploads and deletes in between — approximate between scans; `scanned_at` says when the last walk finished |
| `branches[].free_fraction` | what `pfrd` weighs by |
| `branches[].min_free_bytes` | `MinFreeSpace` resolved against this filesystem |
| `branches[].scrub` | absent when `ScrubInterval` is off |
| `reaper.skipped_for` | offline branches that made the last pass a no-op |
| `reaper.held_by` | quarantined, unhealed directory manifests (`store:hash`) that keep the reaper from sweeping |
| `cache` | absent when `CachePath` is empty |

`io/fhclient` exposes it as `Client.AdminStats`.

## `tie filehost status`

The command-line view of the same endpoint, one row per branch (TSV, or
`--format json`):

```
host  store  branch  path  mode  online  total_bytes  free_bytes  free_percent
min_free_bytes  blobs  blob_bytes  quarantined  scrub_checked
scrub_last_complete  offline_reason
```

Without `--host` it asks every configured `[FileHosts.<name>]` once per URL and
account. The account needs the admin role, so give it its own entry (it may
share the URL of the one used for uploads):

```toml
[FileHosts.media-admin]
URL = "https://<filehost>:1162"
Username = "ops"
Password = "…"
```

```bash
tie filehost status --host media-admin
```

It is made for cron: **exit 0** all clear; **1** a branch is offline, a branch
holds quarantined blobs, or the reaper is held by an unhealed manifest (each is
explained on stderr); **4** a filehost could not be reached or refused the
request.

## Configuration reference (disk and integrity keys)

| Key | Where | Default | Meaning |
|---|---|---|---|
| `Branches` | `[[BlobPaths]]` | — | the store's disks; exclusive with `Path` |
| `Policy` | `[[BlobPaths]]` | `"pfrd"` | `pfrd`, `mfs` or `ff` |
| `Path` | `[[BlobPaths.Branches]]` | — | the branch root |
| `ID` | `[[BlobPaths.Branches]]` | — (required) | from `init-branch` |
| `Mode` | `[[BlobPaths.Branches]]` | `"rw"` | `rw`, `nc` or `ro` |
| `MinFreeSpace` | `[[BlobPaths.Branches]]` | none | size or percentage kept free |
| `ScrubInterval` | top level | off | Go duration between pass starts |
| `ScrubBandwidthMB` | top level | `20` | scrub read rate cap; negative = none |
| `UsageScanInterval` | top level | `"6h"` | blob recount interval; `"0"` = start-up only |
| `Role = "admin"` | `[[Users]]` | — | grants `/-/admin/` on top of write |

A disk change (adding, retiring, changing a mode) is a config edit and a
restart; the filehost never rewrites its own config.

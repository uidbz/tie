# Job logs: what the record holds, and what the disk holds

A container's output is the largest thing a job produces, and the most
dangerous thing to store carelessly. This document explains the split the
runner makes — a bounded window in the job record, the complete bytes in a file
beside the store — and what each endpoint and client does with that split.

## Why the record cannot hold a log

The job history lives in the embedded triple store, and the store indexes every
byte of every stored value: a value is chunked into 24-byte pieces, each chunk
gets an entry in a value trie, and each level of that chain carries its own
index structures. Measured on a single value in an otherwise empty store:

| value size | heap the store needs | insert |
|---|---|---|
| 1 MB   | 134 MB   | 104 ms |
| 10 MB  | 1.33 GB  | 1.03 s |
| 241 MB | 30.5 GB  | 21.4 s |

So a stored value costs roughly **127 times its size**, and it costs that on
every start (load replays every stored chunk) and in every read that touches
the collection. One job that printed 230 MB of log produced:

- a 620 MB store directory and a 30 GB process;
- a 41 s startup;
- 2.6 s for each query that enumerated the collection, because the number of
  value-trie levels follows the longest value (230 MB / 24 bytes = 9.6 M
  levels), not the number of records.

An uncapped log is therefore not a disk-space question. It is a cost charged to
every request that touches any job in the same collection, and it is paid again
on every restart.

## The rule

```
job record        bounded window of the log: head + "elided" marker + tail
                  plus log_bytes, the size of the whole log
store directory   logs/<job id>.log — the complete log, in order
GET /api/logs/…   serves that file, Range-aware
```

- **The window** is what `/api/status` and the job list carry, and what the
  store indexes. It keeps the head (how the job was invoked) and the most recent
  bytes (how it ended) and replaces the middle with a marker that says roughly
  how much it kept. The marker's wording is fixed for a given budget, so a
  client following the log can print new content by finding where it left off.
- **`log_bytes`** says how big the whole log was. A truncated record is honest
  about the size it is not showing; it is also how a follower knows the log grew
  without reading it.
- **The file** is written as the job runs, so nothing is lost and a debugging
  operator reads an ordinary file at ordinary cost. The endpoint flushes a live
  job's buffer before serving, so reading it sees everything printed so far.
- The file name is derived from the job id and filtered: it cannot name a path,
  and a colliding-looking id gets a hash suffix.

## Sizing

`MaxInlineLogKB` in the runner config sets the window (default 64 KiB, hot
reloaded, applied to jobs that start after the reload). The default is small on
purpose: at the measured ~127× a 64 KiB window costs about 8 MB of index per
job, where 256 KiB would cost about 32 MB. A runner holding a week of a few
thousand jobs should not need gigabytes for their log windows. Raising the
window trades memory and startup time for seeing more of a log without the log
endpoint.

The job's error field (`ErrorMsg`) gets the same head-and-tail treatment at a
smaller bound (32 KiB), because one error marker per output line grows it the
same way. It has no spill file: there is no reason for a job's error output to
reach megabytes, and the marker makes it obvious when even that bound was hit.

## Following a log

`tie-run logs -f <job id>` prefers the file:

1. poll `/api/status` (which it needs for job state anyway);
2. if `log_bytes` is larger than what it has printed, fetch
   `GET /api/logs/<job id>` with `Range: bytes=<offset>-` and print the reply;
3. an offset past the end (416) means the file was replaced or reaped under the
   follower: reset to 0 and keep going.

That costs the new bytes per poll instead of the whole log, and it follows the
complete log rather than the window.

When the client has no DeployKey for the job's image, or the runner has no log
file, the follow falls back to the window in the status record. That fallback
has to handle a window that slides rather than grows, so it aligns on the last
line it printed; if that line has already scrolled out of the window, it says so
and prints the newest part. Going silent is the failure mode that makes a
follow useless, so it is the one that gets a marker.

## Reading the complete log

The log endpoint authorizes like cancel — the DeployKey of the job's handler
image — because the file holds strictly more than the bounded copy `/api/status`
returns without a credential. `tie-run logs` resolves that key from the project
file or its config and never prompts: without it, it prints the window and names
the size it is not showing.

404 from the endpoint means there is no file to read: the job's log stayed small
enough to stay in the record, the job predates this layout, or the log has been
reaped. The status record still carries whatever exists.

## Retention, and the space a delete cannot reclaim

Deleting a job removes the records that point at its values; it does not return
the space those values occupied, because the store keeps no reference count on
value chunks and never compacts. So a store that once held an oversized log
pays for it on every start until it is rebuilt, and retention alone never
lowers the bill. Three knobs therefore work together:

- **The ingest cap** (above) stops oversized values being written in the first
  place, which is what keeps a long-lived store cheap.
- **`RetentionDays` in the runner config** makes the runner enforce its own
  history window: it sweeps the store for job and pipeline records older than
  the window, and a reaped job's log file is removed with its record. Records
  still queued or running are not history and survive any window, however old
  they are. The sweep runs once a day, on the runner's cleanup tick, and the
  first one lands on the first tick after startup — a runner restarted more
  often than daily still enforces its policy. `RetentionDays` is hot-reloaded,
  and a change applies to the next sweep.
- **`tie-runner --rebuild-store <from> <to> [-keep-days N]`** writes the records
  still wanted into a fresh directory and reports the byte counts before and
  after. It is also where a job whose log predates the cap gets retired: the
  bytes over the cap move into the new store's log file, so the new index never
  holds them. Rebuilding loads the old store in full, so it costs the memory
  that store already costs at startup — run it where the memory is, with the
  runner stopped.

Say plainly what a sweep does and does not buy, because the difference is
measured, not theoretical. Sweeping removes the *records*: the job stops
appearing in lists and statistics, and nothing new is written about it. It does
not shrink the file, and it does not lower what loading the store costs, because
the bytes of a value that any record once used stay in the index (measured: a
store whose oversized log triple was wiped kept its 620 MB, its 9.6 M index
levels, and its 44 s load). Only a rebuild moves those bytes. So a window is
what keeps a store from growing further; a rebuild is what pays back what
already grew.

Reference-counting value chunks so a delete can reclaim space is a separate,
open piece of engine work (#182); until it exists, "rebuild into a fresh
directory" is the supported answer, and it is a command rather than a manual
export.

Two operational details before running it. The rebuild must run as the user that
owns the store directory: run as root it leaves the new store and its log files
owned by root, which the runner can then neither read nor write. And rehearsing
against a *copy* of a store — the source is never written, only read — is the cheap
way to learn a real store's timing and peak memory before scheduling the swap.

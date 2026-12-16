#!/bin/sh
# tie-blobsync: back up a tie-filehost by pulling its blobs into another one.
#
# Runs `tie sync-blobs` from the primary filehost (the source) into a local
# backup filehost (the target), once per configured store. Meant to run on the
# backup host, so the primary holds no credentials for the backup: a broken or
# compromised primary cannot touch what has already been backed up. sync-blobs
# never deletes, so the backup is an archive — it keeps what the primary's
# reaper later removes (let the backup filehost's own retention handle expiry).
#
# Every upload is re-verified by the target against its content address, so a
# blob that rotted on the primary is refused (and named on stderr) instead of
# being copied; with ScrubInterval set on the primary it is quarantined there
# and can be healed from this backup by running sync-blobs the other way.
#
# Usage:
#   tie-blobsync.sh            one run (systemd timer, cron)
#   tie-blobsync.sh --loop     run forever, TIE_SYNC_INTERVAL apart (OpenRC
#                              supervise-daemon, or any init without timers)
#
# Configuration: /etc/tie/blobsync.conf (override with TIE_BLOBSYNC_CONF), a
# shell fragment of KEY=value lines. Keep it mode 0600: it holds passwords.
#
#   TIE_SYNC_FROM=https://<primary>:1162   source (the filehost to back up)
#   TIE_SYNC_TO=http://127.0.0.1:1162      target (the local backup filehost)
#   TIE_SYNC_STORES="default media"        stores to copy, same name on both
#                                          sides; empty = each default store
#   TIE_SYNC_FROM_USER=backup              a read-role account on the primary
#   TIE_SYNC_FROM_PASSWORD=...
#   TIE_SYNC_TO_USER=...                   a write-role account on the backup
#   TIE_SYNC_TO_PASSWORD=...
#   TIE_SYNC_INSECURE=0                    1 = skip TLS verification
#   TIE_SYNC_INTERVAL=6h                   --loop only: s, m, h or d suffix
#   TIE_SYNC_STATUS=/var/lib/tie/blobsync.status
#                                          last run: time, exit code, summary
#   TIE_BIN=/usr/local/bin/tie
#
# Exit status (one run): that of tie sync-blobs — 0 everything copied, 1 some
# blobs skipped (rotten or reaped at the source; see stderr), 2 usage,
# 4 a filehost unreachable or refusing.
set -u

conf="${TIE_BLOBSYNC_CONF:-/etc/tie/blobsync.conf}"
if [ -r "$conf" ]; then
	# shellcheck disable=SC1090
	. "$conf"
fi

: "${TIE_SYNC_FROM:?set TIE_SYNC_FROM in $conf}"
: "${TIE_SYNC_TO:?set TIE_SYNC_TO in $conf}"
TIE_BIN="${TIE_BIN:-/usr/local/bin/tie}"
TIE_SYNC_INTERVAL="${TIE_SYNC_INTERVAL:-6h}"
TIE_SYNC_STATUS="${TIE_SYNC_STATUS:-/var/lib/tie/blobsync.status}"
# sync-blobs reads the passwords from these variables itself, so they never
# appear in a process listing.
export TIE_SYNC_FROM_PASSWORD="${TIE_SYNC_FROM_PASSWORD:-}"
export TIE_SYNC_TO_PASSWORD="${TIE_SYNC_TO_PASSWORD:-}"

run_once() {
	set -- sync-blobs --from "$TIE_SYNC_FROM" --to "$TIE_SYNC_TO"
	[ -n "${TIE_SYNC_FROM_USER:-}" ] && set -- "$@" --from-user "$TIE_SYNC_FROM_USER"
	[ -n "${TIE_SYNC_TO_USER:-}" ] && set -- "$@" --to-user "$TIE_SYNC_TO_USER"
	[ "${TIE_SYNC_INSECURE:-0}" = 1 ] && set -- "$@" --insecure
	for s in ${TIE_SYNC_STORES:-}; do
		set -- "$@" --all "$s"
	done
	started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
	out=$("$TIE_BIN" "$@")
	rc=$?
	printf '%s\n' "$out"
	if [ -n "$TIE_SYNC_STATUS" ]; then
		{
			printf 'finished=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
			printf 'started=%s\n' "$started"
			printf 'exit=%s\n' "$rc"
			printf '%s\n' "$out"
		} >"$TIE_SYNC_STATUS.tmp" 2>/dev/null && mv "$TIE_SYNC_STATUS.tmp" "$TIE_SYNC_STATUS"
	fi
	return "$rc"
}

# seconds converts 30s / 15m / 6h / 1d (or plain seconds) for sleep, since
# busybox sleep does not always take suffixes.
seconds() {
	n=${1%[smhd]}
	case "$1" in
	*d) echo $((n * 86400)) ;;
	*h) echo $((n * 3600)) ;;
	*m) echo $((n * 60)) ;;
	*) echo "$n" ;;
	esac
}

case "${1:-}" in
--loop)
	pause=$(seconds "$TIE_SYNC_INTERVAL") || exit 2
	while :; do
		run_once
		echo "tie-blobsync: next run in $TIE_SYNC_INTERVAL" >&2
		sleep "$pause"
	done
	;;
"")
	run_once
	;;
*)
	echo "usage: $0 [--loop]" >&2
	exit 2
	;;
esac

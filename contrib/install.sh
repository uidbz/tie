#!/usr/bin/env bash
# Install the tie client, tie-triplestore, and tie-filehost, wiring up the
# triplestore and filehost as system services.
#
# Builds all binaries, installs them to /usr/local/bin, creates a
# dedicated `tie` system user, lays down config in /etc/tie and data dirs in
# /var/lib/tie, then installs service files for whichever init system is
# detected (systemd or OpenRC). The client (tie) is installed too so a server
# box has the CLI on hand. tie-smb (SMB server) is installed and its unit is
# laid down, but not enabled: SMB on port 445 is opt-in.
#
# Usage: sudo ./contrib/install.sh
#
# Re-running is safe: existing config files are never overwritten.
set -euo pipefail

PREFIX="${PREFIX:-/usr/local}"
BINDIR="$PREFIX/bin"
CONFDIR="/etc/tie"
DATADIR="/var/lib/tie"
TIE_USER="tie"

# Resolve repo root from this script's location (contrib/ -> repo root).
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

log() { printf '\033[1;32m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m==>\033[0m %s\n' "$*" >&2; }
die() { printf '\033[1;31merror:\033[0m %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "must run as root (try: sudo $0)"
command -v go >/dev/null 2>&1 || die "go toolchain not found in PATH"

# --- Detect init system --------------------------------------------------
INIT=""
if [ -d /run/systemd/system ]; then
	INIT="systemd"
elif command -v rc-update >/dev/null 2>&1; then
	INIT="openrc"
else
	warn "no supported init system detected; binaries and config will be installed, but no service will be set up"
fi
log "init system: ${INIT:-none}"

# --- Build --------------------------------------------------------------
# The version the binaries report is injected the way the Makefile and the
# ebuilds inject it. This script builds with -buildvcs=false (no VCS stamping,
# so a build from a tarball works), which also strips the build info the
# version package would otherwise fall back to — so without ldflags every
# installed binary answers "dev", and `GET /-/version` on a production
# filehost says nothing about what is actually deployed. Override with
# `sudo VERSION=v0.7.3 ./contrib/install.sh` when installing from a tarball.
VERSION="${VERSION:-$(git -C "$REPO_ROOT" describe --tags --always --dirty 2>/dev/null || echo dev)}"
LDFLAGS="-X github.com/uidbz/tie/version.Version=$VERSION"

log "building binaries (static, version $VERSION)"
for bin in tie tie-triplestore tie-filehost tie-smb; do
	( cd "$REPO_ROOT" && CGO_ENABLED=0 go build -buildvcs=false -ldflags "$LDFLAGS" -o "$SCRIPT_DIR/$bin" "./cmd/$bin" )
done

# --- User ---------------------------------------------------------------
if ! id "$TIE_USER" >/dev/null 2>&1; then
	log "creating system user '$TIE_USER'"
	if command -v useradd >/dev/null 2>&1; then
		useradd --system --home-dir "$DATADIR" --shell /usr/sbin/nologin "$TIE_USER"
	elif command -v adduser >/dev/null 2>&1; then
		# busybox/alpine adduser
		adduser -S -H -h "$DATADIR" -s /sbin/nologin "$TIE_USER"
	else
		die "no useradd/adduser found to create the '$TIE_USER' user"
	fi
else
	log "system user '$TIE_USER' already exists"
fi

# --- Binaries -----------------------------------------------------------
log "installing binaries to $BINDIR"
install -d "$BINDIR"
install -m 0755 "$SCRIPT_DIR/tie" "$BINDIR/tie"
install -m 0755 "$SCRIPT_DIR/tie-triplestore" "$BINDIR/tie-triplestore"
install -m 0755 "$SCRIPT_DIR/tie-filehost" "$BINDIR/tie-filehost"
install -m 0755 "$SCRIPT_DIR/tie-smb" "$BINDIR/tie-smb"
rm -f "$SCRIPT_DIR/tie" "$SCRIPT_DIR/tie-triplestore" "$SCRIPT_DIR/tie-filehost" "$SCRIPT_DIR/tie-smb"
# The backup job (pull a primary filehost into this one). Laid down on every
# host, enabled on none: it only belongs on a backup host.
install -d "$PREFIX/lib/tie"
install -m 0755 "$SCRIPT_DIR/backup/tie-blobsync.sh" "$PREFIX/lib/tie/tie-blobsync.sh"

# --- Data dirs ----------------------------------------------------------
log "creating data dirs under $DATADIR"
install -d -o "$TIE_USER" -g "$TIE_USER" -m 0755 "$DATADIR" "$DATADIR/db" "$DATADIR/data"

# --- Config -------------------------------------------------------------
install -d -m 0755 "$CONFDIR"

# install_config <example-src> <dest> <path-key> <path-value>
# Copies the example (once), pointing the named path key at the installed data
# dir. Config holds credentials, so it is chmod 0640 and owned by the tie user.
install_config() {
	local src="$1" dest="$2" key="$3" val="$4"
	if [ -e "$dest" ]; then
		log "keeping existing $dest"
		return
	fi
	log "installing $dest"
	sed "s#^${key} = .*#${key} = \"${val}\"#" "$src" > "$dest"
	chown "$TIE_USER:$TIE_USER" "$dest"
	chmod 0640 "$dest"
}

install_config "$REPO_ROOT/cmd/tie-triplestore/tie-triplestore.toml.example" \
	"$CONFDIR/tie-triplestore.toml" "DbPath" "$DATADIR/db"
install_config "$REPO_ROOT/cmd/tie-filehost/tie-filehost.toml.example" \
	"$CONFDIR/tie-filehost.toml" "BlobPath" "$DATADIR/data"
install_config "$REPO_ROOT/cmd/tie-smb/tie-smb.toml.example" \
	"$CONFDIR/tie-smb.toml" "TieConfig" "$CONFDIR/config.toml"
if [ ! -e "$CONFDIR/blobsync.conf" ]; then
	log "installing $CONFDIR/blobsync.conf (backup job; holds passwords: 0600)"
	install -m 0600 -o "$TIE_USER" -g "$TIE_USER" "$SCRIPT_DIR/backup/blobsync.conf.example" "$CONFDIR/blobsync.conf"
fi

# --- Service files ------------------------------------------------------
case "$INIT" in
systemd)
	log "installing systemd units"
	install -m 0644 "$SCRIPT_DIR/systemd/tie-triplestore.service" /etc/systemd/system/tie-triplestore.service
	install -m 0644 "$SCRIPT_DIR/systemd/tie-filehost.service" /etc/systemd/system/tie-filehost.service
	install -m 0644 "$SCRIPT_DIR/systemd/tie-smb.service" /etc/systemd/system/tie-smb.service
	install -m 0644 "$SCRIPT_DIR/systemd/tie-blobsync.service" /etc/systemd/system/tie-blobsync.service
	install -m 0644 "$SCRIPT_DIR/systemd/tie-blobsync.timer" /etc/systemd/system/tie-blobsync.timer
	systemctl daemon-reload
	log "enabling services"
	systemctl enable tie-triplestore.service tie-filehost.service
	cat <<-EOF

	Done. Edit config in $CONFDIR (especially [[Users]] in tie-triplestore.toml), then:
	    systemctl start tie-triplestore tie-filehost
	    systemctl status tie-triplestore tie-filehost

	tie-smb (SMB server on port 445) is installed but not enabled: point its
	TieConfig at your tie client config (default $CONFDIR/config.toml), set
	[[Users]], then opt in with:
	    systemctl enable --now tie-smb

	On a backup host, fill in $CONFDIR/blobsync.conf and enable the backup job:
	    systemctl enable --now tie-blobsync.timer
	EOF
	;;
openrc)
	log "installing OpenRC service scripts"
	install -m 0755 "$SCRIPT_DIR/openrc/tie-triplestore" /etc/init.d/tie-triplestore
	install -m 0755 "$SCRIPT_DIR/openrc/tie-filehost" /etc/init.d/tie-filehost
	install -m 0755 "$SCRIPT_DIR/openrc/tie-smb" /etc/init.d/tie-smb
	install -m 0755 "$SCRIPT_DIR/openrc/tie-blobsync" /etc/init.d/tie-blobsync
	log "adding services to the default runlevel"
	rc-update add tie-triplestore default
	rc-update add tie-filehost default
	cat <<-EOF

	Done. Edit config in $CONFDIR (especially [[Users]] in tie-triplestore.toml), then:
	    rc-service tie-triplestore start
	    rc-service tie-filehost start

	tie-smb (SMB server on port 445) is installed but not in any runlevel: point
	its TieConfig at your tie client config (default $CONFDIR/config.toml), set
	[[Users]], then opt in with:
	    rc-update add tie-smb default && rc-service tie-smb start
	It runs as $TIE_USER, so binding 445 needs
	    setcap 'cap_net_bind_service=+ep' $BINDIR/tie-smb
	(or set ListenOn to a high port).

	On a backup host, fill in $CONFDIR/blobsync.conf and start the backup job:
	    rc-update add tie-blobsync default && rc-service tie-blobsync start
	(or run $PREFIX/lib/tie/tie-blobsync.sh from cron instead).
	EOF
	;;
*)
	cat <<-EOF

	Binaries and config installed. Start them manually, e.g.:
	    $BINDIR/tie-triplestore   -config $CONFDIR/tie-triplestore.toml
	    $BINDIR/tie-filehost -config $CONFDIR/tie-filehost.toml
	EOF
	;;
esac

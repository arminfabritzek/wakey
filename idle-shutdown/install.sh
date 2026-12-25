#!/usr/bin/env bash
# install.sh - install wakey idle-shutdown (Ubuntu 22.04, systemd).
# Idempotent: safe to run again after an update. Never overwrites an
# existing /etc/wakey/idle.conf. Usage: sudo ./install.sh
#
# DESTDIR=/some/dir installs into a staging tree and skips systemctl
# (used by the test suite).

set -eu -o pipefail

SRC=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
DESTDIR="${DESTDIR:-}"
BIN_DIR="$DESTDIR/usr/local/bin"
CONF_DIR="$DESTDIR/etc/wakey"
UNIT_DIR="$DESTDIR/etc/systemd/system"

say() { printf '==> %s\n' "$*"; }

if [ -z "$DESTDIR" ] && [ "$(id -u)" -ne 0 ]; then
	echo "install.sh must run as root: sudo $0" >&2
	exit 1
fi

for tool in curl ss loginctl nvidia-smi; do
	if ! command -v "$tool" >/dev/null 2>&1; then
		say "WARNING: '$tool' not found; wod-idle-check will treat the machine as NOT idle until it is installed"
	fi
done

say "create $BIN_DIR, $CONF_DIR, $UNIT_DIR"
install -d -m 0755 "$BIN_DIR" "$CONF_DIR" "$UNIT_DIR"

for f in wod-idle-check wod-stay-awake; do
	say "install $BIN_DIR/$f"
	install -m 0755 "$SRC/$f" "$BIN_DIR/$f"
done

if [ -e "$CONF_DIR/idle.conf" ]; then
	say "keep existing $CONF_DIR/idle.conf (not overwritten; defaults are in $SRC/idle.conf)"
else
	say "install $CONF_DIR/idle.conf (DRY_RUN=1: nothing will be powered off yet)"
	install -m 0644 "$SRC/idle.conf" "$CONF_DIR/idle.conf"
fi

for f in wod-idle.service wod-idle.timer; do
	say "install $UNIT_DIR/$f"
	install -m 0644 "$SRC/$f" "$UNIT_DIR/$f"
done

if [ -n "$DESTDIR" ]; then
	say "DESTDIR is set: skipping systemctl"
else
	say "systemctl daemon-reload"
	systemctl daemon-reload
	say "systemctl enable --now wod-idle.timer"
	systemctl enable --now wod-idle.timer
fi

say "done. Watch the checks with: journalctl -u wod-idle.service -f"
say "when the log looks right, set DRY_RUN=0 in /etc/wakey/idle.conf"

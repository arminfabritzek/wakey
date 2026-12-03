#!/usr/bin/env bash
# uninstall.sh - remove wakey idle-shutdown. Idempotent.
# Usage: sudo ./uninstall.sh [--purge]
#   --purge  also delete /etc/wakey (idle.conf and the stay-awake flag)
#
# DESTDIR=/some/dir works on a staging tree and skips systemctl
# (used by the test suite).

set -eu -o pipefail

DESTDIR="${DESTDIR:-}"
BIN_DIR="$DESTDIR/usr/local/bin"
CONF_DIR="$DESTDIR/etc/wakey"
UNIT_DIR="$DESTDIR/etc/systemd/system"
STATE_DIR="$DESTDIR/run/wakey"

say() { printf '==> %s\n' "$*"; }

purge=0
case "${1:-}" in
'') ;;
--purge) purge=1 ;;
*)
	echo "usage: $0 [--purge]" >&2
	exit 2
	;;
esac

if [ -z "$DESTDIR" ] && [ "$(id -u)" -ne 0 ]; then
	echo "uninstall.sh must run as root: sudo $0" >&2
	exit 1
fi

if [ -n "$DESTDIR" ]; then
	say "DESTDIR is set: skipping systemctl"
else
	say "systemctl disable --now wod-idle.timer"
	systemctl disable --now wod-idle.timer 2>/dev/null || say "(timer was not active)"
	say "systemctl stop wod-idle.service"
	systemctl stop wod-idle.service 2>/dev/null || true
fi

remove() {
	if [ -e "$1" ]; then
		say "remove $1"
		rm -rf -- "$1"
	else
		say "already absent: $1"
	fi
}

remove "$UNIT_DIR/wod-idle.timer"
remove "$UNIT_DIR/wod-idle.service"
remove "$BIN_DIR/wod-idle-check"
remove "$BIN_DIR/wod-stay-awake"
remove "$STATE_DIR"

if [ -z "$DESTDIR" ]; then
	say "systemctl daemon-reload"
	systemctl daemon-reload
fi

if [ "$purge" -eq 1 ]; then
	remove "$CONF_DIR"
else
	say "keep $CONF_DIR (configuration; use --purge to delete it)"
	if [ -e "$CONF_DIR/stay-awake" ]; then
		say "note: $CONF_DIR/stay-awake still exists"
	fi
fi

say "done"

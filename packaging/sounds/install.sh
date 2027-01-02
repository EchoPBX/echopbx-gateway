#!/bin/sh
# Installs the EchoPBX sound sync on the Asterisk machine. Run as root, with
# echopbx-sounds.service next to this script:
#   sh install.sh <echopbx-sounds binary>
# Safe to run again, also to upgrade. DESTDIR installs under another root
# without changing owners; SKIP_SYSTEMD=1 leaves systemd alone.
set -eu
umask 022

destdir="${DESTDIR:-}"
here="$(cd "$(dirname "$0")" && pwd)"
binary="${1:-}"

state=/var/lib/asterisk/echopbx
include="#include $state/musiconhold.conf"
moh="$destdir/etc/asterisk/musiconhold.conf"
env_file="$destdir/etc/echopbx/sounds.env"

fail() {
	echo "install.sh: $*" >&2
	exit 1
}

# Everything is checked before anything is changed.
[ -n "$binary" ] && [ -f "$binary" ] || fail "usage: sh install.sh <echopbx-sounds binary>"
[ -f "$here/echopbx-sounds.service" ] || fail "echopbx-sounds.service is not next to this script"
[ -f "$moh" ] || fail "$moh not found; is this the Asterisk machine?"
if [ -z "$destdir" ]; then
	[ "$(id -u)" -eq 0 ] || fail "run as root"
	id asterisk >/dev/null 2>&1 || fail "there is no asterisk user"
fi

own() {
	[ -n "$destdir" ] || chown -h asterisk:asterisk "$1"
}

# The sounds directory of Asterisk is kept as it is when it exists.
[ -d "$destdir/var/lib/asterisk/sounds" ] || mkdir -p "$destdir/var/lib/asterisk/sounds"
for dir in "$destdir/var/lib/asterisk/sounds/echopbx" "$destdir$state" "$destdir$state/music"; do
	[ ! -L "$dir" ] || fail "$dir is a symlink"
	mkdir -p "$dir"
	chmod 0755 "$dir"
	own "$dir"
done

# The class file must exist before it is included: Asterisk rejects the whole
# of musiconhold.conf otherwise.
classes="$destdir$state/musiconhold.conf"
[ ! -L "$classes" ] || fail "$classes is a symlink"
[ -f "$classes" ] || : >"$classes"
chmod 0644 "$classes"
own "$classes"

mkdir -p "$destdir/usr/local/bin" "$destdir/etc/systemd/system" "$destdir/etc/echopbx"

# Renamed into place, as a running program cannot be written over.
program="$destdir/usr/local/bin/echopbx-sounds"
cp "$binary" "$program.new"
chmod 0755 "$program.new"
mv -f "$program.new" "$program"

cp "$here/echopbx-sounds.service" "$destdir/etc/systemd/system/echopbx-sounds.service"
chmod 0644 "$destdir/etc/systemd/system/echopbx-sounds.service"

if [ ! -f "$env_file" ]; then
	(umask 077 && printf 'ECHOPBX_URL=\nECHOPBX_SYNC_TOKEN=\n' >"$env_file")
fi
chmod 0640 "$env_file"
own "$env_file"

# Both files are written aside and renamed into place, so that a full disk
# leaves no half of either. cp -p keeps the mode and, run as root, the owner.
if ! grep -qxF "$include" "$moh"; then
	backup="$moh.bak-echopbx"
	target="$moh"
	# A symlink stays one: the file it points to is replaced.
	[ ! -L "$moh" ] || target="$(readlink -f "$moh")"
	tmp=
	trap 'rm -f ${tmp:+"$tmp"}' EXIT
	if [ ! -f "$backup" ]; then
		tmp="$(mktemp "$backup.XXXXXX")"
		cp -p "$target" "$tmp"
		mv -f "$tmp" "$backup"
	fi
	tmp="$(mktemp "$target.XXXXXX")"
	cp -p "$target" "$tmp"
	# A last line without a newline would swallow the include.
	[ -z "$(tail -c 1 "$tmp")" ] || echo >>"$tmp"
	printf '%s\n' "$include" >>"$tmp"
	mv -f "$tmp" "$target"
fi

if [ "${SKIP_SYSTEMD:-}" != 1 ]; then
	systemctl daemon-reload
	systemctl enable echopbx-sounds
	if grep -q '^ECHOPBX_URL=.' "$env_file" && grep -q '^ECHOPBX_SYNC_TOKEN=.' "$env_file"; then
		systemctl restart echopbx-sounds
	else
		echo "Set ECHOPBX_URL and ECHOPBX_SYNC_TOKEN in $env_file, then: systemctl start echopbx-sounds"
	fi
fi

echo "Installed. Load the include with: asterisk -rx 'moh reload'"

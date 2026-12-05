#!/bin/sh
# Entrypoint of the Reya Browser image (run under tini, which reaps orphaned processes).
#
# It checks that the data directory, and the directory of each configured token file, is
# writable by the container's user, and says how to fix it when it is not (a host directory
# mounted on /data usually belongs to another user).
#
# When the configuration names token files through REYA_BROWSER_SERVER_API_TOKEN_FILE or
# REYA_BROWSER_SERVER_OPERATOR_TOKEN_FILE (as the opt-in network setup does) and a file does
# not exist yet, it is created here with a new random token, mode 0600, owned by this user.
# Tokens are never printed. Without those variables the service makes its own token files in
# the data directory on first start.
set -eu
umask 077

die() {
	echo "reya-entrypoint: $*" >&2
	exit 1
}

writable() {
	d=$1
	[ -d "$d" ] || mkdir -p "$d" 2>/dev/null || die "cannot create $d as uid $(id -u)"
	if [ ! -w "$d" ]; then
		owner=$(stat -c '%u:%g' "$d" 2>/dev/null || echo unknown)
		die "$d is not writable by the container user (uid $(id -u)); it belongs to $owner. Use a named volume, or give the mounted host directory to that user: sudo chown -R $(id -u):$(id -g) <host directory>"
	fi
}

writable "${REYA_BROWSER_HOME:-/data}"

for f in "${REYA_BROWSER_SERVER_API_TOKEN_FILE:-}" "${REYA_BROWSER_SERVER_OPERATOR_TOKEN_FILE:-}"; do
	[ -n "$f" ] && [ ! -e "$f" ] || continue
	writable "$(dirname "$f")"
	tmp="$f.new.$$"
	# 32 random bytes, base64url without padding (43 characters): the format the service
	# writes itself.
	if ! head -c 32 /dev/urandom | base64 | tr -d '\n=' | tr '+/' '-_' >"$tmp"; then
		rm -f "$tmp"
		die "could not make a token for $f"
	fi
	if [ "$(($(wc -c <"$tmp")))" -ne 43 ]; then
		rm -f "$tmp"
		die "the token made for $f has the wrong length"
	fi
	mv "$tmp" "$f"
done
exec "$@"

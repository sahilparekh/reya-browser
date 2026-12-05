#!/bin/sh
# Smoke test of the container image: start the service with the network opt-in, check its
# health, run doctor, open about:blank through the API and in a CLI session, check that the
# Host and token checks hold, and stop it. Needs docker, curl and jq.
#
#   docker build -t reya-browser:ci . && docker/smoke-test.sh reya-browser:ci
set -eu

image="${1:-reya-browser:ci}"
name="reya-smoke-$$"
port="${SMOKE_PORT:-19333}"
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
cleanup() {
	status=$?
	if [ "$status" -ne 0 ]; then
		echo "--- container log"
		docker logs "$name" 2>&1 | tail -n 60 || true
	fi
	docker rm -f "$name" >/dev/null 2>&1 || true
	docker volume rm -f "$name-data" "$name-agent" >/dev/null 2>&1 || true
	rm -rf "$work"
	exit "$status"
}
trap cleanup EXIT INT TERM

fail() { echo "FAIL: $*" >&2; exit 1; }

# A vault key as a mounted file, readable only by the image's user (uid 10001). Docker Desktop
# shows bind-mounted files as the container user's; on Linux the owner must be set.
(umask 077 && head -c 32 /dev/urandom | base64 >"$work/vault-key")
if [ "$(uname -s)" = Linux ] && [ "$(id -u)" != 10001 ]; then
	sudo chown 10001:10001 "$work/vault-key"
fi

docker run -d --name "$name" \
	--shm-size=1g \
	--security-opt "seccomp=$here/seccomp-chrome.json" \
	-p "127.0.0.1:$port:9333" \
	-v "$name-data:/data" -v "$name-agent:/agent-token" \
	-v "$work/vault-key:/run/secrets/reya_vault_key:ro" \
	-e REYA_BROWSER_VAULT_KEY_FILE=/run/secrets/reya_vault_key \
	-e REYA_BROWSER_SERVER_BIND=0.0.0.0 \
	-e REYA_BROWSER_SERVER_ALLOW_REMOTE=true \
	-e REYA_BROWSER_SERVER_ALLOWED_HOSTS=reya-browser \
	-e REYA_BROWSER_SERVER_API_TOKEN_FILE=/agent-token/agent-token \
	-e REYA_BROWSER_SERVER_OPERATOR_TOKEN_FILE=/data/operator-token \
	-e REYA_BROWSER_SERVER_INSECURE_REMOTE=true \
	-e REYA_BROWSER_SERVER_AGENT_TOKEN_REMOTE=true \
	"$image" >/dev/null

echo "--- waiting for the health check"
i=0
until [ "$(docker inspect -f '{{.State.Health.Status}}' "$name")" = healthy ]; do
	i=$((i + 1))
	[ "$i" -le 90 ] || fail "not healthy after 90 s"
	[ "$(docker inspect -f '{{.State.Running}}' "$name")" = true ] || fail "the container exited"
	sleep 1
done
docker exec "$name" reya-browser status

echo "--- doctor"
docker exec "$name" reya-browser doctor || echo "(doctor reported failures; see above)"

echo "--- files and modes"
docker exec "$name" sh -c 'stat -c "%a %U %n" /data /data/operator-token /agent-token/agent-token'
[ "$(docker exec "$name" stat -c %a /data/operator-token)" = 600 ] || fail "operator token is not 0600"
[ "$(docker exec "$name" stat -c %a /agent-token/agent-token)" = 600 ] || fail "agent token is not 0600"

echo "--- API from the host"
base="http://127.0.0.1:$port"
# The token goes to curl through a config on stdin, never on a command line or in the log.
api() {
	tok=$(docker exec "$name" cat /agent-token/agent-token)
	printf 'header = "Authorization: Bearer %s"\n' "$tok" | curl -sS -K - "$@"
}
code=$(curl -sS -o /dev/null -w '%{http_code}' "$base/v1/tools")
[ "$code" = 401 ] || fail "a request without a token got $code, want 401"
code=$(api -o /dev/null -w '%{http_code}' -H 'Host: attacker.example' "$base/v1/tools")
[ "$code" = 403 ] || fail "a foreign Host got $code, want 403"
code=$(api -o /dev/null -w '%{http_code}' -H 'Host: reya-browser:9333' "$base/v1/tools")
[ "$code" = 200 ] || fail "the allowed Host got $code, want 200"
client=$(api -X POST "$base/v1/clients" | jq -r '.data.client // .client')
[ -n "$client" ] && [ "$client" != null ] || fail "no client id"
api -X POST -H "X-Reya-Client: $client" -H 'Content-Type: application/json' \
	-d '{"url":"about:blank"}' "$base/v1/open" >"$work/open.json"
jq -e '.ok != false and (.error == null)' "$work/open.json" >/dev/null || { cat "$work/open.json"; fail "open about:blank failed"; }
echo "open about:blank through the API: ok"

echo "--- an API key from the host"
docker exec "$name" reya-browser key create smoke --out /data/smoke.key
[ "$(docker exec "$name" stat -c %a /data/smoke.key)" = 600 ] || fail "the key file is not 0600"
keyapi() {
	key=$(docker exec "$name" cat /data/smoke.key)
	printf 'header = "Authorization: Bearer %s"\n' "$key" | curl -sS -K - "$@"
}
code=$(keyapi -o /dev/null -w '%{http_code}' "$base/v1/tools")
[ "$code" = 200 ] || fail "the API key got $code, want 200"
docker exec "$name" reya-browser key list | grep -q smoke || fail "the key is not listed"
! docker exec "$name" grep -qF "$(docker exec "$name" cut -c22- /data/smoke.key)" /data/api-keys.json || fail "the key store holds the key"
docker exec "$name" reya-browser key revoke smoke
code=$(keyapi -o /dev/null -w '%{http_code}' "$base/v1/tools")
[ "$code" = 401 ] || fail "the revoked key got $code, want 401"
echo "API key: ok"

echo "--- a CLI session in the container"
docker exec "$name" reya-browser open about:blank

echo "--- vault with the mounted key file"
secret="smoke-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
printf '%s' "$secret" | docker exec -i "$name" reya-browser secret add SMOKE_PW --domains example.com --stdin
docker exec "$name" reya-browser secret list | grep -q SMOKE_PW || fail "the secret is not listed"

echo "--- nothing secret in the container log"
docker logs "$name" >"$work/log" 2>&1
for f in /agent-token/agent-token /data/operator-token /data/smoke.key; do
	tok=$(docker exec "$name" cat "$f")
	! grep -qF "$tok" "$work/log" || fail "a token is in the container log"
done
! grep -qF "$secret" "$work/log" || fail "the secret value is in the container log"
! docker inspect "$name" | grep -qF "$secret" || fail "the secret value is in the container's configuration"

echo "--- stop"
# The service stops when asked; the container ends with it, which also ends this exec.
docker exec "$name" reya-browser stop || true
code=$(docker wait "$name")
[ "$code" = 0 ] || fail "the service exited with $code"
echo "smoke test passed"

#!/usr/bin/env bash
# Smoke-tests the Docker image end to end: the container starts and can write
# its volume, orders work, and the book survives both a graceful restart
# (SIGTERM: snapshot on exit) and a kill (SIGKILL: WAL replay on start).
#
#	docker build -t go-matching-engine:smoke .
#	scripts/docker-smoke.sh go-matching-engine:smoke
set -euo pipefail

IMAGE=${1:-go-matching-engine:smoke}
PORT=${PORT:-18080}
NAME=engine-smoke-$$
VOLUME=engine-smoke-$$
BASE=http://localhost:$PORT
URL=$BASE/v1/markets/BTC-USD

cleanup() {
	docker rm -f "$NAME" >/dev/null 2>&1 || true
	docker volume rm "$VOLUME" >/dev/null 2>&1 || true
}
trap cleanup EXIT

fail() {
	echo "FAIL: $*" >&2
	echo "--- container logs ---" >&2
	docker logs "$NAME" >&2 || true
	exit 1
}

wait_ready() {
	for _ in $(seq 50); do
		curl -fsS "$BASE/healthz" >/dev/null 2>&1 && return
		sleep 0.2
	done
	fail "server did not become ready"
}

post() { curl -sS -X POST "$URL/orders" -d "$1"; }
book() { curl -fsS "$URL/book"; }

expect() {
	case "$1" in
	*"$2"*) ;;
	*) fail "response $1 does not contain $2" ;;
	esac
}

# A named volume, as in the README: its ownership comes from the image.
docker run -d --name "$NAME" -p "$PORT:8080" -v "$VOLUME:/data" "$IMAGE" >/dev/null
wait_ready
echo "started"

expect "$(post '{"side":"sell","type":"limit","price":"100.25","quantity":"2"}')" '"status":"resting"'
expect "$(post '{"side":"buy","type":"limit","price":"100.25","quantity":"0.5"}')" '"status":"filled"'
expect "$(post '{"side":"buy","type":"limit","price":"99","quantity":"1"}')" '"status":"resting"'
expect "$(post '{"side":"buy","type":"limit","tif":"FOK","price":"101","quantity":"9"}')" '"reason":"fok_not_fillable"'
before=$(book)
expect "$before" '"seq":4'
echo "orders ok"

# docker restart sends SIGTERM: the engine snapshots every market on exit.
docker restart "$NAME" >/dev/null
wait_ready
docker logs "$NAME" 2>&1 | grep -q 'stopped cleanly' || fail "no clean shutdown on SIGTERM"
docker logs "$NAME" 2>&1 | grep -q 'snapshot_seq=4 replayed=0' || fail "did not recover from the snapshot"
[ "$(book)" = "$before" ] || fail "book changed across graceful restart: $(book), want $before"
echo "graceful restart ok"

# SIGKILL leaves no new snapshot: the order after it must come back from the WAL.
expect "$(post '{"side":"sell","type":"limit","price":"101","quantity":"1"}')" '"seq":5'
before=$(book)
docker kill "$NAME" >/dev/null
docker start "$NAME" >/dev/null
wait_ready
docker logs "$NAME" 2>&1 | grep -q 'snapshot_seq=4 replayed=1' || fail "did not replay the WAL after kill"
[ "$(book)" = "$before" ] || fail "book changed across kill: $(book), want $before"
echo "kill recovery ok"

echo "PASS: docker smoke test"

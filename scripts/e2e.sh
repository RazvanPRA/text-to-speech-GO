#!/usr/bin/env bash
# End-to-end check on the compose stack (fake engine, real Postgres, real
# AAC). The device pairs like the phone (pair -json, then POST /v1/pair).
# The client is killed mid-job, the server is killed twice (once while the
# client is connected), and the client must still end up with one .m4a per
# sentence, every chapter delivered and no text left in Postgres. Finally the
# device is removed and its token must stop working.
# Run through ./dev.sh e2e. Book text, the code and the token are never printed.
set -euo pipefail
cd "$(dirname "$0")/.."

compose() { docker compose "$@"; }
hostpath() { pwd -W 2>/dev/null || pwd; }
stamp=$(date +%s)
work=out/e2e-$stamp
mkdir -p "$work"
book_id="e2e-$stamp"
chapters=12
per_chapter=25

say() { printf '== %s\n' "$*"; }

# Kill only the long-running server container: `compose kill server` would
# also kill the one-off client containers, which belong to the same service.
kill_server() {
  local ids
  ids=$(docker ps -q --filter label=com.docker.compose.project=abook-voice \
    --filter label=com.docker.compose.service=server --filter label=com.docker.compose.oneoff=False)
  [ -n "$ids" ] || { echo "no server container to kill" >&2; exit 1; }
  # shellcheck disable=SC2086
  docker kill $ids >/dev/null
}

wait_healthy() {
  for _ in $(seq 1 60); do
    if curl -fsS http://127.0.0.1:7878/healthz >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  echo "server not healthy after 60s" >&2
  exit 1
}

say "book: $chapters chapters x $per_chapter sentences"
: > "$work/book.txt"
for c in $(seq 1 "$chapters"); do
  for s in $(seq 1 "$per_chapter"); do
    echo "E2E chapter $c, sentence $s, run $stamp: a fox jumps over the lazy dog." >> "$work/book.txt"
  done
  echo >> "$work/book.txt"
done
total=$((chapters * per_chapter))

say "stack up (fake engine, 40 ms per sentence)"
ABV_ENGINE=fake ABV_FAKE_DELAY=40ms compose up -d --build
wait_healthy

say "pairing: code from 'pair -json', token from POST /v1/pair"
# Only the code matters here; the host only goes into the QR code's URI.
code=$(compose exec -T server abook-voice pair -host 10.0.0.2 -json | sed -n 's/.*"code":"\([0-9]\{6\}\)".*/\1/p')
[ -n "$code" ] || { echo "no pairing code" >&2; exit 1; }
# Secrets go to curl through files (umask 077), never on a command line (ps).
device_id=""
cleanup() {
  [ -z "$device_id" ] || compose exec -T server abook-voice device remove "$device_id" >/dev/null 2>&1 || true
  rm -f "$work/token" "$work/pair.json" "$work/auth.hdr"
}
trap cleanup EXIT
pair_body() { (umask 077; printf '{"code":"%s","name":"%s"}' "$code" "$1" > "$work/pair.json"); }
pair_body "e2e $stamp"
paired=$(curl -fsS -X POST http://127.0.0.1:7878/v1/pair -H 'Content-Type: application/json' -d @"$work/pair.json")
token=$(printf '%s' "$paired" | sed -n 's/.*"token":"\([A-Za-z0-9_-]*\)".*/\1/p')
device_id=$(printf '%s' "$paired" | sed -n 's/.*"deviceId":"\([^"]*\)".*/\1/p')
[ -n "$token" ] && [ -n "$device_id" ] || { echo "pairing failed" >&2; exit 1; }
pair_body again
again=$(curl -s -o /dev/null -w '%{http_code}' -X POST http://127.0.0.1:7878/v1/pair -H 'Content-Type: application/json' -d @"$work/pair.json")
[ "$again" = 401 ] || { echo "FAIL: reusing the pairing code got HTTP $again, want 401" >&2; exit 1; }
# The client reads the token from a file: not on a command line, not in the env.
(umask 077; printf '%s\n' "$token" > "$work/token"; printf 'Authorization: Bearer %s\n' "$token" > "$work/auth.hdr")

run_client() { # $1: container name, $2: log file
  MSYS_NO_PATHCONV=1 compose run --rm -T --no-deps --name "$1" \
    -v "$(hostpath)/out:/out" -w /out server \
    client -url ws://server:7878/v1/ws -token-file "/out/e2e-$stamp/token" -f "/out/e2e-$stamp/book.txt" \
    -o "/out/e2e-$stamp/got" -book-id "$book_id" -m fake -v fake-a -timeout 10m > "$2" 2>&1
}

say "client 1 starts; after 4s the server and the client are killed"
run_client "abv-e2e-client1-$stamp" "$work/client1.log" &
sleep 4
kill_server
docker kill "abv-e2e-client1-$stamp" >/dev/null 2>&1 || true
wait || true

say "server restarts; client 2 resumes; after 4s the server is killed again"
ABV_ENGINE=fake ABV_FAKE_DELAY=40ms compose up -d server
wait_healthy
run_client "abv-e2e-client2-$stamp" "$work/client2.log" &
client_pid=$!
sleep 4
kill_server
sleep 2
ABV_ENGINE=fake ABV_FAKE_DELAY=40ms compose up -d server
wait_healthy
if ! wait "$client_pid"; then
  echo "client 2 failed:" >&2
  cat "$work/client2.log" >&2
  exit 1
fi
tail -n 1 "$work/client2.log"

say "checks"
dir="$work/got/$book_id/fake-fake-a"
files=$(find "$dir" -name '*.m4a' | wc -l | tr -d ' ')
parts=$(find "$dir" -name '*.part' | wc -l | tr -d ' ')
[ "$files" -eq "$total" ] || { echo "FAIL: $files .m4a files, want $total" >&2; exit 1; }
[ "$parts" -eq 0 ] || { echo "FAIL: $parts .part files left" >&2; exit 1; }
job_id=$(grep -o '"jobId":"[^"]*"' "$work/got/$book_id/.abv-job" | cut -d'"' -f4)
sql="SELECT (SELECT count(*) FROM chapters WHERE job_id='$job_id' AND status<>'delivered')
          || ' ' || (SELECT count(*) FROM sentences WHERE job_id='$job_id' AND text IS NOT NULL);"
read -r undelivered with_text < <(compose exec -T postgres sh -c "psql -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\" -tA -c \"$sql\"")
[ "$undelivered" -eq 0 ] || { echo "FAIL: $undelivered chapters not delivered" >&2; exit 1; }
[ "$with_text" -eq 0 ] || { echo "FAIL: $with_text sentences still hold text" >&2; exit 1; }
if compose logs server 2>&1 | grep -q -F -e "lazy dog" -f "$work/token"; then
  echo "FAIL: server logs contain sentence text or the token" >&2
  exit 1
fi

say "revocation: device remove, then the token is refused"
compose exec -T server abook-voice device remove "$device_id" >/dev/null
device_id=""
status=$(curl -s -o /dev/null -w '%{http_code}' -H @"$work/auth.hdr" http://127.0.0.1:7878/v1/models)
[ "$status" = 401 ] || { echo "FAIL: the removed device's token got HTTP $status, want 401" >&2; exit 1; }
echo "PASS: $files files, every chapter delivered, no text left (job $job_id)"
echo "      the stack still runs with the fake engine: ./dev.sh up to restore your .env settings"

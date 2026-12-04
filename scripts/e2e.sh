#!/usr/bin/env bash
# End-to-end check of S6 on the compose stack (fake engine, real Postgres,
# real AAC). The client is killed mid-job, the server is killed twice (once
# while the client is connected), and the client must still end up with one
# .m4a per sentence, every chapter delivered and no text left in Postgres.
# Run through ./dev.sh e2e. Book text is generated and never printed.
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

say "device token"
token=$(compose exec -T server abook-voice device add "e2e $stamp" | awk '/^token /{print $2}')
[ -n "$token" ] || { echo "no token" >&2; exit 1; }

run_client() { # $1: container name, $2: log file
  # The token travels in the environment, not on a command line (ps).
  MSYS_NO_PATHCONV=1 ABV_TOKEN="$token" compose run --rm -T --no-deps --name "$1" -e ABV_TOKEN \
    -v "$(hostpath)/out:/out" -w /out server \
    client -url ws://server:7878/v1/ws -f "/out/e2e-$stamp/book.txt" \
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
if compose logs server 2>&1 | grep -q "lazy dog"; then
  echo "FAIL: server logs contain sentence text" >&2
  exit 1
fi
echo "PASS: $files files, every chapter delivered, no text left (job $job_id)"
echo "      the stack still runs with the fake engine: ./dev.sh up to restore your .env settings"

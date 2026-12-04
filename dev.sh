#!/usr/bin/env bash
# Single entry point for local work (Git Bash on Windows, or Linux).
# Everything runs in Docker; `make <target>` calls this script.
set -euo pipefail
cd "$(dirname "$0")"

compose() { docker compose "$@"; }
tools() { compose --profile tools run --rm -T tools "$@"; }

cmd="${1:-help}"
shift || true

case "$cmd" in
  up)     if grep -qsF 'PUBLISH_ADDR=0.0.0.0' .env; then
            echo "warning: PUBLISH_ADDR=0.0.0.0 publishes 7878 on every interface; set it to HOST_LAN_IP (docs/security.md)" >&2
          fi
          compose up -d --build "$@" ;;
  down)   compose down "$@" ;;
  logs)   compose logs -f --tail=200 "${@:-server}" ;;
  ps)     compose ps ;;
  psql)   compose exec postgres sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB"' ;;
  tools)  compose --profile tools build tools ;;
  fmt)    tools gofmt -w . ;;
  lint)   tools golangci-lint run ./... ;;
  test)   tools go test -race -count=1 "${@:-./...}" ;;
  check)
    tools sh -c '
      set -e
      echo "== gofmt";  out=$(gofmt -l .); [ -z "$out" ] || { echo "$out"; exit 1; }
      echo "== sqlc";   sqlc diff
      echo "== go vet"; go vet ./...
      echo "== lint";   golangci-lint run ./...
      echo "== test";   go test -race -count=1 ./...
    ' ;;
  go)     tools go "$@" ;;
  sqlc)   tools sqlc "${@:-generate}" ;;
  e2e)    bash scripts/e2e.sh ;;
  models) compose run --rm --no-deps server models "${@:-list}" ;;
  say)    # WAVs land in ./out (bind mount); the text is never printed
          mkdir -p out
          MSYS_NO_PATHCONV=1 compose run --rm --no-deps -v "$(pwd -W 2>/dev/null || pwd)/out:/out" -w /out server say "$@" ;;
  device) compose exec -T server abook-voice device "$@" ;;   # add <name> | list | remove <id> (stack must be up)
  pair)   compose exec server abook-voice pair "$@" ;;        # one-time code + QR for the phone (stack must be up; needs HOST_LAN_IP)
  client) # -f book.txt (put it in ./out), ABV_TOKEN=<t> in the env [-m kokoro] [-v af_heart]; audio lands in ./out/<book>/; text is never printed
          mkdir -p out
          MSYS_NO_PATHCONV=1 compose run --rm --no-deps -e ABV_TOKEN -v "$(pwd -W 2>/dev/null || pwd)/out:/out" -w /out server client -url ws://server:7878/v1/ws "$@" ;;
  health) curl -fsS "http://127.0.0.1:7878/healthz"; echo ;;
  firewall) # Windows only, from an elevated shell: inbound rule for the Private profile (-Remove to undo)
          powershell.exe -NoProfile -ExecutionPolicy Bypass -File "$(pwd -W 2>/dev/null || pwd)/scripts/firewall.ps1" "$@" ;;
  help|*)
    cat <<'EOF'
usage: ./dev.sh <command>
  up | down | logs [svc] | ps | psql | health   compose stack
  check                                          gofmt + vet + golangci-lint + go test -race (in Docker)
  lint | test [pkgs] | fmt                       single steps (in Docker)
  go <args> | sqlc [generate|diff|vet]           run go or sqlc in the toolbox
  tools                                          rebuild the toolbox image
  e2e                                            end-to-end: client and server killed mid-job (fake engine)
  models [list|fetch|verify] [id...]             manage voice models in the models volume
  say [-m kokoro] [-v af_heart] -f f.txt | -- "text"  synthesize to ./out/ (WAV; put book text in a file in ./out)
  pair [-host ip] [-json]                        one-time pairing code + QR for the phone (stack must be up)
  device add <name> | list | remove <id>         device tokens for dev/CLI; remove disconnects the device
  firewall [-Port 7878] [-Remove]                Windows Firewall rule, Private profile only (elevated shell)
  client -f book.txt [-m kokoro] (ABV_TOKEN=..)  reference client: submit ./out/book.txt, audio in ./out/<book>/
                                                 (or -token-file /out/<file>: the token stays out of ps and the env)
EOF
    ;;
esac

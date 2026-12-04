# CLAUDE.md: abook-voice-server (text-to-speech-GO)

A Go TTS server that runs locally in Docker, with PostgreSQL. It pushes generated audio, chapter by chapter, over a WebSocket to the ABook Android app (`C:\ModDeInvatare\ABook`). The design is in `PLAN.md`, and §0 is authoritative.

## Git rules (mandatory)
- **Never `git push`. Never create a PR.** The owner does both.
- Commits use the repo's local identity (`Razvan Prajanu`). There is no Claude author, no `Co-Authored-By` and no other trailer.
- **One branch per milestone**: `s<N>-<name>` (for example `s1-database`), created from `main`, or from the previous milestone's branch if that one isn't merged yet.
- **One commit per step**, made only after a green `./dev.sh check`. Messages are imperative and end with the step, for example `Add Postgres job queue (S5 step 3)`.
- `.gitattributes` forces LF.

## Running things
- No Go, gcc or Python toolchain is used on the host: **everything runs through Docker** via `./dev.sh <cmd>` (`check`, `test`, `lint`, `up`, `down`, `logs`, `psql`, `health`, `e2e`, `pair`, `device`, `client`, `firewall`). `make <cmd>` is a thin wrapper for Linux CI; `make` is not installed on the Windows PC.
- The `fake` engine (`internal/engine/fake`) is used for every test that doesn't need a real model.

## Code rules
- Book text **never** appears in logs, metrics, errors or panics. Log `sha1` and `len` only.
- Small packages under `internal/`, with interfaces at the edges (stores, engines) and fakes for tests.
- `docs/protocol.md` is the contract with the phone. A change to the protocol means updating the golden tests and that document in the same commit.
- Pin versions: sherpa-onnx **1.13.8** (the same as the app), Postgres 17, and Docker base images by tag.

## Agents (`.claude/agents/`)
`go-engine-dev`, `db-queue-dev`, `ws-protocol-dev`, `docker-ops`, `test-runner`, `security-reviewer` (read-only), `contract-auditor` (read-only, works across both repos). Run `security-reviewer` at the end of every milestone, and `contract-auditor` whenever the protocol or the Kotlin client changes.

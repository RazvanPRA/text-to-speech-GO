# abook-voice-server – Plan

A Go server that runs on a PC on the home network. It generates text-to-speech with **any voice model** (Kokoro, Piper, Matcha, Kitten, XTTS, F5-TTS…) and streams the audio to the phone over a WebSocket. The first client is the ABook app. It sends the sentences of a chapter and puts the audio it receives into its prepared-audio cache, so the player doesn't change.

## 0. Owner decisions, 2026-12-03 (they replace any older text below that conflicts with them)

| Before | Now |
| --- | --- |
| A native binary on Windows | **Everything runs in Docker** (`docker compose up`). cgo builds inside a Linux build image. The host needs no gcc or Python. |
| The server keeps no jobs or text | **PostgreSQL 17 (in Docker) is the database for the whole process**: devices, jobs, chapters, sentences, audio cache, deliveries. Sentence text is stored until the phone acks its chapter, then purged (`text = NULL`). Text never appears in logs. |
| Per-sentence streaming; the client resends what is missing on reconnect | **Delivery is per chapter and resumable.** The phone submits a whole book, and the server works in the background through a Postgres queue (`SKIP LOCKED`). Each finished chapter is pushed over the WebSocket, with progress after each sentence. The server resends unacked chapters on reconnect and resumes work after a restart. |
| Wire format `pcm16` only | `aac` (AAC-LC mono `.m4a`, written straight into the phone's `AudioCache`) is preferred, with `pcm16` as the fallback. |
| mDNS discovery | Docker Desktop's bridge network can't announce mDNS, so pairing uses a QR code or a manual entry of `HOST_LAN_IP`. mDNS stays optional for a native run. |
| GPU is a risk | Optional compose profile `gpu` (a CUDA image of sherpa-onnx, NVIDIA through WSL2; the PC has an RTX 4050). |
| The ABook client is unspecified | **Native Kotlin** (OkHttp WebSocket inside `AbookTts`, writing to `AudioCache`). JavaScript only gets status and progress events. |

The milestones in §6 and the protocol in §4 have been updated to match. Git rules are in `CLAUDE.md`.

## 1. Goal and scope

**Goal**
- Prepare a whole book 5–20× faster than on the phone (on the owner's phone, Kokoro is slower than speech).
- Support any voice model, added through a manifest file, with no change to the protocol or the phone.
- Ship one Go binary: `abook-voice serve | models | say | bench`.

**Out of scope**
- The cloud. The server listens on the LAN only. It never sends text out and uses no external API keys.
- Accounts and multiple users. There is one owner, paired with a token.
- Storing books. The server receives sentences, not PDFs, and keeps the text only until the phone acks the chapter (see §0).

## 2. Decisions

1. **Go 1.26 with cgo, built inside Docker.** The CLI uses stdlib `flag` with a small dispatcher (no cobra). Nested commands such as `models list|fetch|verify` dispatch the same way. Native synthesis goes through [sherpa-onnx-go](https://github.com/k2-fsa/sherpa-onnx-go), which covers Kokoro, Piper/VITS, Matcha, Kitten and the other ONNX models in sherpa-onnx. The version is pinned to **1.13.8**, the same as the app (2.x dropped espeak-ng, which Piper needs).
2. **"Any model" means one engine interface with these adapters:**
   - `sherpa`: in process, through cgo. This is the fast path and the default.
   - `sidecar`: a separate process (usually Python) that implements `proto/engine.proto` over gRPC. This is how models that exist only in PyTorch come in: XTTS-v2, F5-TTS, StyleTTS2, Chatterbox, Orpheus…
   - `command`: runs an executable that reads text on stdin and writes WAV on stdout (for example `piper`). Handy for quick tests.
   - `openai-http` (optional): any **local** server with `/v1/audio/speech` (for example Kokoro-FastAPI). The URL is accepted only if it points to localhost or a private IP.

   `onnxruntime_go` is not used directly: each model needs its own front end (phonemizer, tokenizer), and sherpa-onnx already has it.
3. **The wire format is PCM16 mono at the model's rate** (Kokoro at 24 kHz is 48 KB/s). A 10-hour book is ~1.7 GB, a few minutes over Wi-Fi. The phone converts to AAC anyway (`AudioCache.store` → `AacCodec`). FLAC and Opus can come later, negotiated in `hello`.
4. **Synthesis always runs at speed 1.0.** Speed and pitch are applied at playback, on the phone (ABook M6, decision 4). The server never receives a speed, so the audio stays valid whenever the speed changes.
5. **Text never appears in the logs.** The books are copyrighted, so only hashes and lengths are logged. The server cache is keyed by a hash. The text lives only in Postgres (`sentences.text`) until its chapter is acked, then it is purged (§0).
6. **Every model has an exact signature.** The manifest holds a URL and a SHA-256 for each file, and `models fetch` refuses any mismatch (as `npm run tts:model` does).
7. **Parity with the phone is checked, not assumed.** A different onnxruntime build (another CPU, a GPU) can produce small sample differences. The parity test compares the RMS of the difference against a threshold, not byte for byte.

## 3. Architecture

```
cmd/abook-voice/          main: serve, models (list|fetch|verify), say, bench
internal/engine/          the Engine interface, Registry, types (Voice, Request, Chunk)
internal/engine/sherpa/   sherpa-onnx-go adapter (Kokoro, Piper, Matcha, Kitten…)
internal/engine/sidecar/  gRPC client for proto/engine.proto
internal/engine/command/  subprocess stdin → WAV
internal/engine/openaihttp/ local server compatible with /v1/audio/speech
internal/engine/fake/     test engine (a sine wave, length proportional to the text)
internal/models/          YAML manifest, fetch, SHA-256 check, model directory
internal/audio/           float32 ↔ PCM16, resampling, WAV, (later FLAC/Opus), normalization
internal/scheduler/       Postgres-backed queue workers, priorities, retries, cancel (asks internal/engine for a model instance)
internal/audiostore/      content-addressed audio files indexed in audio_cache (built in S4; replaces "internal/cache")
internal/purge/           daily clean-up: leftover text, idle jobs, audio cache LRU cap, temp files
internal/keylock/         per-key locks shared by audiostore and purge
internal/protocol/        JSON messages + binary frames, versioned (v1)
internal/server/          WebSocket /v1/ws, HTTP /v1/*, /healthz, /metrics
internal/auth/            pairing (code/QR), token, constant-time comparison
internal/discovery/       (optional, native run only) mDNS announcement _abook-voice._tcp
internal/db/              pgx pool, goose migrations, sqlc queries, LISTEN/NOTIFY listener + scheduler lock
internal/store/           JobStore, CacheStore, DeviceStore (Postgres + in-memory fakes)
proto/engine.proto        the sidecar contract
sidecars/python/          adapter skeleton + an example (XTTS or F5-TTS)
models/<id>/model.yaml    manifests (model files are never committed)
configs/config.example.yaml
docs/protocol.md          the protocol specification (source of truth for clients)
```

### The engine interface

```go
type Engine interface {
    Info() EngineInfo                       // id, kind, version
    Load(ctx context.Context, m models.Manifest) (Model, error)
}

type Model interface {
    Voices() []Voice                        // key, name, languages, sampleRate
    Synthesize(ctx context.Context, r Request) (Audio, error)
    Close() error
}

type Request struct {
    Voice string                            // "af_heart", "lessac", "ref:alice" (cloning)
    Text  string
    Lang  string                            // "en-US"
    Extra map[string]string                 // model-specific options, from the manifest
}

type Audio struct {
    Samples    []float32                    // mono, [-1, 1]
    SampleRate int
}
```

A model is used by one thread at a time, like `ModelHost.use` in the app. Parallelism comes from **several instances** of the same model (`instances` in the config), each with `num_threads` threads. **The instance pool belongs to `internal/engine`** (the Registry hands out an instance with `Acquire(ctx, model)` and takes it back with `Release`). The scheduler only claims work and calls `Acquire`.

### A model manifest (`models/kokoro-v1_0-int8/model.yaml`)

```yaml
id: kokoro-v1_0-int8
engine: sherpa
kind: kokoro
version: "1.0"
license: Apache-2.0
sampleRate: 24000
languages: [en-US]
files:
  - path: model.int8.onnx
    url: "<pinned in S2: the v1.0 multi-lang int8 archive, not v0_19, whose 11 speakers have different sids>"
    sha256: "<to fill in>"
  # voices.bin, tokens.txt, espeak-ng-data/ ...
voices:
  - { key: af_heart,   sid: 3,  name: "Kokoro · Heart" }
  - { key: af_bella,   sid: 2,  name: "Kokoro · Bella" }
  - { key: am_michael, sid: 16, name: "Kokoro · Michael" }
  - { key: am_fenrir,  sid: 14, name: "Kokoro · Fenrir" }
defaults: { instances: 2, numThreads: 4, provider: cpu }
```

The voice keys and `sid`s are the ones in ABook's `NeuralModels.kt`, so the audio lands in the same folder (`<model>-<speaker>`).

### Scheduler

- Three priorities: **`now`** (the next sentence to play), **`soon`** (the prefetch window) and **`prepare`** (the rest of the book). A `now` request jumps ahead of `prepare` requests, but doesn't interrupt a synthesis that already started.
- `job.cancel` removes everything that hasn't started from the queue. Whatever is already running finishes, but isn't sent.
- **Flow control** is per chapter: at most `chaptersInFlight` (2) chapters are pushed to a device before it sends `chapter.ack`. This keeps the phone's memory in check.
- The server cache is checked before synthesis: a hit is sent at once.

**As built in S5 (2026-12-04; details in `docs/queue.md`):**
- The unit of work is one sentence. It is claimed in a short transaction (`FOR UPDATE SKIP LOCKED`) and synthesized outside any transaction, so `job.cancel` never waits on a worker. The claim ranks chapters first (`coalesce(chapter boost, job priority)`, oldest job, chapter), then takes the lowest pending sentence. On a 30k-sentence job a claim takes about 1.4 ms and a completion about 2.5 ms.
- Priority applies per chapter: `job.priority` from the phone becomes a chapter **boost**. There is no per-sentence `now`.
- Each registered model gets as many workers as it has `instances`, and they only claim that model's jobs.
- **Fencing by `attempts`:** complete, retry, fail and release apply only to the current claim, so a cancelled job, a recovered claim or a stale worker records nothing.
- Completions of a job are serialized on the job row. A chapter settles exactly once, as `ready`, or as `failed` when none of its sentences succeeded. A job becomes `done` when no work is left. An empty chapter is ready at close, and an empty job is done at close.
- **Retries:**
  - Permanent errors fail at once: `unknown_voice`, `empty_text`, `unknown_model`, `no_text`.
  - Other errors retry with a delay of `retryBase·2^(n-1)`, up to `queue.maxAttempts` (3).
  - A sentence that fails for good loses its text at once.
- **Restart:** `RecoverClaims` puts orphaned claims back in the queue, or fails them as `crashed` once they have used all their attempts. A graceful stop hands the claim back without counting the attempt.
- Only one server runs the workers on a database. It holds an advisory lock on the LISTEN connection until every worker has stopped, and it stops claiming while that lock is lost.
- **Events for the S6 hub:** `scheduler.Observer` has `SentenceDone` (with `rtf`, `cached` and per-chapter and per-job counts), `SentenceFailed`, `ChapterSettled` and `JobFinished`. Each call is isolated against panics.
- **Retention (daily purge):** a `queued` job idle for `jobRetention` (30 days) is cancelled and its text purged. A `ready` chapter never acked within that time loses its text but keeps its audio, so a late ack still works.

## 4. Protocol (v1)

The full specification lives in `docs/protocol.md`, guarded by golden tests.

**v1 as decided on 2026-12-03 (replaces the older table further down):**

| Direction | Message | Contents |
| --- | --- | --- |
| C → S | `hello` | `token`, `deviceId`, `client`, `protocol: 1`, `formats: ["aac","pcm16"]` |
| S → C | `welcome` | `server`, `format`, `models[]`, `jobs[]` (`jobId`, `status`, `done`, `total`, `undeliveredChapters[]`) |
| C → S | `job.open` → `job.chapter` ×N → `job.close` | `jobId`, `bookId`, `model`, `voice`, `lang`, `priority`, `chapterCount`; then each chapter as `{chapter, sentences:[{idx,text}]}` |
| S → C | `job.accepted` | `jobId`, `total`, `cached` |
| S → C | `job.progress` | `jobId`, `chapter`, `done`, `total`, `rtf` (throttled) |
| S → C | `chapter.begin` → binary `audio` ×N → `chapter.end` | one finished chapter |
| C → S | `chapter.ack` | `jobId`, `chapter`: marks the chapter delivered and purges its text |
| C → S | `job.cancel`, `job.priority` | move a chapter forward (the user opened it) |
| S → C | `sentence.error`, `job.done`, `error` | |

Binary frame `ABK2`: `magic "ABK2" | jobLen u8 | jobId | chapter u32 | idx u32 | textSha1 [20] | durationMs u32 | rate u32 | format u8 (1=pcm16, 2=aac) | len u32 | data`. The fields `textSha1` and `durationMs` give the phone's cache file name `<sha1>_<ms>.m4a` directly. At most 2 chapters are in flight before an ack arrives.

**As built in S6 (2026-12-04; the contract is `docs/protocol.md`, pinned by `internal/protocol/testdata/golden`):**
- **Auth.** A device token (32 random bytes, base64url) comes from `abook-voice device add`. Only its SHA-256 is stored. `hello` carries the token, and HTTP `/v1/*` takes it as `Bearer`. Pairing arrives in S7.
- **Formats.** The server stores one format (`audio.format`) and never transcodes. A `hello` whose `formats` list lacks that format gets `unsupported_format`.
- **Connections.** There is one connection per device: a new `hello` replaces the old connection (`replaced`). At most `maxConnections` devices connect at once, and at most `2·maxConnections+4` sockets may still be in `hello`, with a 4 KiB read limit until `hello` succeeds.
- **Models.** `job.open` resolves the model through `engine.Registry.Resolve` (the id, or the manifest's `appModel`), so only installed and loaded models are accepted (S5 carry-over). `welcome.models[].app` and `welcome.jobs[].app` give the app name the cache folder uses.
- **Limits.**
  - At most `maxActiveJobs` (4) open or queued jobs per device.
  - `maxJobSentences` is checked against the sentences already stored. A stored chapter never grows (`AddChapter` ignores a resend), so neither a resend nor a reconnect resets the count.
  - Indexes, lengths (UTF-16 units) and text are checked at the edge. A violation cancels the job (`invalid_job`).
- **Push.** The hub is the scheduler's `Observer`, but the database decides what to push. `UndeliveredChapters` (ready or failed, not acked, job not cancelled) is read on connect, on an ack, on `ChapterSettled`, and every `server.sweepEvery` (5 s). The sweep covers a server that doesn't hold the scheduler lock.
  - Each sentence goes out as an ABK2 frame or as a `sentence.error`, in idx order between `chapter.begin` and `chapter.end`.
  - A `failed` chapter is pushed too, and acked like any other: it keeps its status and gets `delivered_at`.
  - The in-flight window is held in memory per connection, so every unacked chapter is resent after a reconnect.
- **Progress.** `job.progress` is throttled per job (`server.progressEvery`, 500 ms) and flushed when a chapter settles. `done` counts sentences that have audio. `job.done` follows `JobFinished`, or `CloseJob` for an empty job.
- **HTTP.** `GET /v1/models`, `POST /v1/synthesize` (WAV, normalized, not cached) and `GET /v1/jobs` all need the Bearer token. `/metrics` moves to S10.
- **Reference client.** `abook-voice client` (`internal/client`) stores files exactly as `AudioCache` does. It writes a chapter's state to `.abv-job` before acking it, resumes from that file, and reconnects with backoff. The `queue` dev tool is gone; `startQueue` lives in `cmd/abook-voice/worker.go`.
- **"Done when" is checked two ways:**
  - `TestClientGetsEveryChapterAcrossRestarts`: the client is killed before an ack and the server is restarted twice, once while the client is connected.
  - `./dev.sh e2e` on the compose stack (fake engine with `ABV_FAKE_DELAY`, real AAC): client and server are killed mid-job, and the client ends with 300/300 files, every chapter delivered and no text left.

*The original draft (ABK1, per sentence) is kept below for reference:*

**WebSocket `/v1/ws`.** Control messages are JSON text frames, and audio comes in binary frames.

| Direction | Message | Contents |
| --- | --- | --- |
| C → S | `hello` | `token`, `client` ("abook-android/0.9"), `protocol: 1`, `formats: ["pcm16"]` |
| S → C | `welcome` | `server`, `protocol`, the chosen `format`, `models[]` with their voices |
| C → S | `job.submit` | `jobId`, `model`, `voice`, `lang`, `priority`, `sentences: [{idx, text}]` |
| C → S | `job.cancel` | `jobId` |
| C → S | `ack` | `jobId`, `credit` |
| S → C | *(binary)* `audio` | one sentence, see below |
| S → C | `sentence.error` | `jobId`, `idx`, `code`, `message` |
| S → C | `job.progress` | `jobId`, `done`, `total`, `rtf` |
| S → C | `job.done` | `jobId` |
| S → C | `error` | `code` (`unauthorized`, `unknown_model`, `busy`…), then the connection closes |

**The binary `audio` frame** (little-endian):

```
magic   [4]byte  "ABK1"
jobLen  u8       + jobId [jobLen]byte (UTF-8)
idx     u32      index of the sentence in the job
rate    u32      sample rate
format  u8       1 = pcm16
count   u32      number of samples
data    []byte
```

**Resuming.** The server keeps no jobs after a disconnect. On reconnect, the client resends only the sentences it is missing (it knows them from its own cache).

**HTTP** (for tests, other clients and diagnostics):
- `GET /v1/models`: the loaded models and their voices;
- `POST /v1/synthesize` `{model, voice, text}` → `audio/wav`;
- `GET /healthz`, `GET /metrics` (Prometheus: RTF per model, queue lengths, cache hits).

## 5. Security and network

- Inside the container the server binds `:7878`. On the host, compose publishes it on `PUBLISH_ADDR` (set it to the LAN IP to avoid other interfaces), and a Windows firewall rule allows the Private profile only. Docker Desktop NATs the client's address, so the private-IP check is a second line of defence and the token is the real guard.
- **Pairing.** `abook-voice pair` shows a 6-digit code and a QR code (`abook://voice-server?host=…&port=…&code=…`). The phone exchanges it for a 32-byte token, stored hashed in the Postgres `devices` table.
- The token is sent in `hello`. The first message must be `hello`, within 5 s. The token is compared in constant time. Requests are rate-limited per IP.
- Limits: at most 400 characters per sentence (ABook's `MAX_SENTENCE_CHARS`), 30,000 sentences per job, 4 connections.
- TLS is optional: a self-signed certificate, with its fingerprint pinned on the phone at pairing. The default on the LAN is `ws://`, with a `network_security_config` that allows cleartext traffic to private IPs only.
- **Discovery:** through the pairing QR code (`HOST_LAN_IP`). mDNS `_abook-voice._tcp` is optional and only for a native, non-Docker run.

**As built in S7 (2026-12-04; details in `docs/security.md`, the contract in `docs/protocol.md`):**
- **Pairing.**
  - `abook-voice pair` (`./dev.sh pair`) stores a 6-digit code (hashed) in `pairings`, valid for 5 minutes and usable once. It prints the code and a terminal QR code of `abook://voice-server?host=…&port=…&code=…`, then waits until the code is used, expires or Ctrl-C.
  - The phone sends `POST /v1/pair {code, name}` and gets `{token, deviceId, server, protocol}`.
  - Only one code exists at a time. After 5 wrong codes in total it is burned. `-json` serves scripts and e2e.
  - `device add` stays for development.
- **Revocation.** `DeleteDevice` sends `NOTIFY abv_devices` in its transaction. Every serve process runs a lock-free listener (it retries until connected) that calls `Hub.RecheckDevices`. The per-connection sweep (5 s) is the fallback. A removed device gets `error{revoked}` (close 1008). In practice it is dropped in about 0.1 s.
- **Edge guards** (`internal/netguard`, `internal/ratelimit`):
  - **Private addresses only:** anything else gets 403 `forbidden` (`server.allowPublicClients` turns this off).
  - **Per-IP token bucket** on `/v1/*` and upgrades (20 burst, 1/s; IPv6 per /64), 429 with `Retry-After`. A valid Bearer token passes an empty bucket, because behind Docker's NAT all clients share one bucket. Clients send it on the upgrade too.
  - **Pairing** has its own bucket of 5 per minute.
- **Job quota.** `CreateJob` locks the device row and checks `maxActiveJobs` and `maxJobsPerHour` (30, cancelled jobs included) in the same transaction. The answers are `too_many_jobs` and a new per-job `rate_limited`.
- **Job ids** must be canonical UUIDs (`bad_message` otherwise), so a `not_found` for another device's job reveals nothing. The ABK2 golden now carries a UUID.
- **Smaller changes:**
  - `client -token-file` (it wins over `ABV_TOKEN`, which wins over `-token`; `-token` prints a warning).
  - `scripts/firewall.ps1` (`./dev.sh firewall`) adds a Private-profile, local-subnet rule and only reports other rules.
  - compose publishes on `127.0.0.1` when `PUBLISH_ADDR` is unset.
  - `/healthz` shows `error` instead of the error detail.
  - Device names refuse control and bidi characters.
- **"Done when"** is covered by tests: a wrong token (WS and HTTP), a missing, oversized or garbage hello, every limit (pending sockets, `busy`, per-IP 429, the pair 429, the 5-try burn, `too_many_jobs` under an 8-way race in both stores, `rate_limited`), a public IP refused, and a cross-process kick through real Postgres (`TestDeviceRemoveKicksLiveConnectionThroughNotify`). `./dev.sh e2e` now pairs through `/v1/pair`, uses `-token-file`, and checks that the token is refused after `device remove`.

## 6. Milestones

Each milestone has **its own branch** (`s<N>-<name>`). Each step ends with a green `./dev.sh check` (run in Docker: `go vet`, `golangci-lint`, `go test -race ./...`) and its own commit.

| Milestone | Branch | What it delivers | Done when |
| --- | --- | --- | --- |
| **S0 Foundation + Docker** | `s0-foundation` | CLAUDE.md, agents, go.mod, CLI skeleton, config, Dockerfile, compose (server + postgres), Makefile, lint, `fake` engine, `/healthz`, CI | `docker compose up` gives a healthy `/healthz`; `make check` is green |
| **S1 Database** | `s1-database` | pgx, goose migrations, sqlc, tables (devices, jobs, chapters, sentences, audio_cache), stores, purge job | migrations apply up and down; store tests pass with `-race` |
| **S2 Models** | `s2-models` | manifest, `models list/fetch/verify`, pinned SHA-256 for Kokoro and Piper | a corrupt file is refused |
| **S3 Sherpa** | `s3-sherpa` | sherpa-onnx-go 1.13.8 in the image, Kokoro and Piper, `say`, parity test | the WAV sounds right; parity RMS is under the threshold |
| **S4 Audio** | `s4-audio` | PCM16, WAV, resample, normalize, AAC `.m4a`, audio volume | tests on synthetic signals |
| **S5 Queue** | `s5-queue` | Postgres SKIP LOCKED queue, priorities, retries, cancel, restart recovery, LISTEN/NOTIFY | killing the server mid-job and restarting finishes the job with no duplicates |
| **S6 Protocol + WS push** | `s6-protocol` | `docs/protocol.md`, hub, chapter push and ack, HTTP, CLI client | the CLI client gets every chapter after client and server restarts |
| **S7 Security** | `s7-security` | pairing (code/QR), token, limits, private IPs, firewall script | tests for wrong token, missing hello, limits |
| **S8 Sidecar** | `s8-sidecar` | gRPC proto, a Python container with XTTS-v2 or F5-TTS | a stopped sidecar gives `sentence.error`, not a crash |
| **S9 GPU + bench** | `s9-gpu` | `Dockerfile.gpu`, `gpu` profile, `bench`, `docs/bench.md` | RTF table for the RTX 4050 |
| **S10 Ops** | `s10-ops` | backup and restore, JSON logs, monitoring profile, README | a fresh install following the README works |

**Progress (2026-12-04):** S0–S7 are done on stacked branches (`s0-foundation` → … → `s6-protocol` → `s7-security`). None is merged into `main` yet. S6 is described in §4 "As built in S6", S7 in §5 "As built in S7". S5's "done when" is checked two ways:
- by `TestCrashMidJobThenRestartFinishesWithoutDuplicates`;
- by hand on the compose stack: 3,000 sentences, `docker compose kill` at 72, then a restart. The job finished at 3000/3000 with 3,001 attempts, so only the interrupted sentence ran twice.

Still open from earlier milestones: the parity test against real phone audio (S3, no phone was attached).

**S6 is done** on `s6-protocol` (from `s5-queue`, 7 commits, not pushed). The S5 carry-overs are all handled:
- unregistered models are refused;
- active jobs are capped per device;
- a client that lacks the stored format gets `unsupported_format` (no transcoding);
- progress is throttled, failed sentences arrive as `sentence.error`, and a `failed` chapter is pushed and acked so the phone synthesizes it locally;
- the `queue` dev tool is replaced by `client`.

`security-reviewer` and `contract-auditor` ran, and their server-side findings were fixed in step 6.

**S7 is done** on `s7-security` (from `s6-protocol`, 7 commits, not pushed). Every S6 carry-over is handled; see §5 "As built in S7". Owner decisions (2026-12-04): UUID job ids instead of per-device keys; codes last 5 minutes and burn after 5 failures; revocation through NOTIFY plus the sweep; TLS deferred. `security-reviewer` found 1 medium (a shared NAT bucket starving the phone) and 7 low issues. `contract-auditor` found 11 doc or code gaps. All were fixed in step 6.

**Carried into S8+:**
- **TLS (S10).** A self-signed certificate, with its fingerprint in the pairing QR code (`fp=…`) and pinned by the phone. Until then the token travels in cleartext on the LAN.
- **Pairing can be delayed by a hostile LAN host.** It can burn codes or empty the pair bucket. It cannot pair. Accepted.
- **A WS `rate_limited` has no `retryAfter` field.** The window is at most an hour. Add the field if the phone needs it.

**For ABook M12** (from the S6 contract audit; app side):
- `AudioCache` needs something like `storeEncoded(bookId, key, bytes, ms)`. It must write through `.part`, update the in-memory index and `totalBytes`, run `makeRoom`, and delete other `<sha1>_*.m4a` of the same text.
- `PrepareRequest` is a flat `texts[]`. The remote path needs chapters (index plus sentences) and a stable `jobId`, persisted as `jobId → (bookId, model, voice)` with the text kept until `job.accepted`.
- The phone sends `formats:["aac"]`. It checks `welcome.limits` (sentence length, sentences per job, `maxMessageBytes` per chapter) before submitting, and falls back to local synthesis when they don't fit. A book with more than 30k sentences needs several jobs.
- `splitLongSentence`'s hard cut can split a surrogate pair. Make it pair-safe, because a lone surrogate changes the SHA-1.
- OkHttp: pace sends by `queueSize()` (its 16 MiB queue), and disable permessage-deflate or accept that it is not negotiated.

**For ABook M11–M13** (from the S7 contract audit; app side):
- **M11:**
  - The release build removes `INTERNET` (`android/app/src/release/AndroidManifest.xml`), and release blocks cleartext. Both change on purpose.
  - A network-security config cannot express IP ranges, so allow cleartext and enforce private hosts in code (mirror `netguard.Allowed`).
- **Deep link `abook://voice-server`:**
  - Add a `voice-server` route in `linking.ts`. `usePendingLink` already keeps a link that arrives during bootstrap.
  - Show the host and ask the user to confirm: the filter is BROWSABLE, so any web page can fire the link.
  - Refuse a non-private host, and bracket an IPv6 host.
  - Keep `code` as a string matching `^[0-9]{6}$`.
  - Never log the URL, and clear the route params after use.
- **Pairing:**
  - Send `POST /v1/pair` with a name of at most 100 code points.
  - Keep the token in private storage only.
  - On 401 `invalid_code`, ask for a new code. On 429, obey `Retry-After`.
- **Connection:**
  - Send `Authorization: Bearer` on the upgrade as well as in `hello`.
  - `unauthorized`, `revoked` and HTTP 401 mean "drop the token and pair again".
  - Branch on the close code and reason (the table in `docs/protocol.md`).
- **Job ids:**
  - Make them with `UUID.randomUUID()` and key the job map by the exact string.
  - After a refused `job.open`, ignore the `not_found` replies to the pipelined chapters and retry later with the same id.

The ABook side has its own milestones, tracked in the app repo: **M11** LAN network foundation, **M12** Kotlin remote voice client, **M13** settings and pairing UI, **M14** preparation through the server with a local fallback.

*Original milestone table, kept for reference:*

| Milestone | What it delivers | Done when |
| --- | --- | --- |
| **S0 Foundation** | repo, `go.mod`, Makefile, golangci-lint, GitHub Actions CI (Linux + Windows), `config.example.yaml`, the `fake` engine | `make check` is green in CI |
| **S1 Models** | YAML manifest, `models fetch/verify/list`, pinned SHA-256 for Kokoro and Piper | `models verify` passes; a corrupt file is refused |
| **S2 Sherpa** | `sherpa` adapter (Kokoro + Piper), `abook-voice say -m kokoro -v af_heart "Hello"` → WAV | the WAV sounds right; parity test against a WAV taken from the phone (RMS under the threshold) |
| **S3 Audio** | PCM16 conversion, WAV, resampling, peak normalization | tests on synthetic signals |
| **S4 Scheduler** | priorities, instances per model, cancel, disk cache | tests with `fake`: priority order, cancel, no races (`go test -race`) |
| **S5 Protocol + WS** | `/v1/ws`, binary frames, credit, HTTP `/v1/*` | golden tests on frames; a CLI client, `abook-voice client`, that prepares a whole text file |
| **S6 Security + network** | pairing, token, mDNS, limits, refusal of public IPs | tests for a wrong token, a missing `hello`, exceeded limits |
| **S7 Sidecar** | `proto/engine.proto`, gRPC client, `sidecars/python` with one PyTorch model (XTTS-v2 or F5-TTS) | `say -m xtts` works through the sidecar; a stopped sidecar gives `sentence.error`, not a crash |
| **S8 Performance** | `bench`: RTF per model, instances and threads; GPU (CUDA) if available | RTF table in `docs/bench.md`; recommended config for your PC |
| **S9 Delivery** | Windows/Linux binaries (goreleaser), Windows service or systemd unit, README | a from-scratch install on the PC by following the README |

## 7. Integration into ABook (separate milestone, in the app repo)

This part is done in `ABook`, after S6. The notes below are for the M10 plan there.

- **`RemoteVoiceSource`** in `com.abook.tts.neural`: an OkHttp WebSocket client on the preparation thread. Each `audio` frame it receives becomes a `Pcm` and goes into `AudioCache.store(bookId, SynthKey, pcm)`. The key is a SHA-1 of the exact sentence text, so the **exact** text segmented by the app must be sent.
- Kokoro or Piper from the server write to the **same folder** as the local voice (`<model>-<speaker>`), so the player and the per-chapter status don't change. A model that exists only on the server gets the id `neural:<model>:<voice>` and a new entry in the voice list, marked "server".
- **Fallback:** if the server goes down, `BookPreparation` continues locally from the sentence where it stopped.
- **Release:** the `INTERNET` permission moves into `src/main`, with a `network_security_config` for private IPs only. The `__tests__/native` test changes deliberately, and decision M6-1 ("on the device only") is updated in `PLAN.md`.
- **Settings:** "Server de voce (LAN)", with on/off, QR pairing, status and speed. A new `Settings` field needs a migration (`addSettingsField`) and a schema in `backupKey.ts`, otherwise older backups are refused. The token does **not** go into the backup.
- The `abook://voice-server?...` deep link comes from the pairing QR code.

## 8. Risks

- **GPU from Go.** The prebuilt sherpa-onnx-go libraries are CPU only. CUDA needs a custom sherpa-onnx build and cgo linking. Checked in S9 (`Dockerfile.gpu`); on CPU, a PC with 8+ cores still clearly beats the phone.
- **cgo on Windows** is avoided: builds run in a Linux Docker image.
- **Kokoro speed on CPU (S3 finding).** Kokoro v1.0 int8 in Docker on this PC has a warm RTF of about 1.15, no better than the phone's 1.2, at 1–8 threads (Piper: 0.07). The speed-up has to come from S9: parallel instances (more workers through the S5 queue), the fp32 model (which breaks int8 parity with the phone) or the RTX 4050. Decide with the owner before S9.
- **A native crash** (a segfault in cgo cannot be recovered) uses up one attempt for every sentence in flight, not only the one that caused it. After `maxAttempts` crashes in a row, they fail as `crashed`. The fix is to claim one sentence at a time after a recovery, if this happens in practice.
- **Model licences.** XTTS-v2 is under the CPML (non-commercial), and espeak-ng is GPL-3. The licence lives in the manifest, and `models list` shows it.
- **Parity.** Kokoro on the PC may sound very slightly different from Kokoro on the phone. If the difference is audible, the server's audio must go into a separate folder.
- **Wi-Fi and Doze on the phone.** The connection can drop in the background. Chapter-level resume (unacked chapters are resent, §0/§4) covers it, and `PrepareService` already runs a foreground service.

## 9. Open questions

1. ~~Which PC/OS?~~ Answered: Windows 11 laptop with an RTX 4050 (6 GB), running Docker Desktop with WSL2.
2. Which PyTorch model comes first in S8: XTTS-v2 (voice cloning, non-commercial licence) or F5-TTS?
3. The repo name: `abook-voice-server` is provisional.

# abook-voice protocol, v1

This is the contract between the server and its clients: the ABook phone (Kotlin, `AbookTts`) and the `abook-voice client` CLI. It is guarded by the golden files in `internal/protocol/testdata/golden`. **A change here changes those files and the code in the same commit**, and `contract-auditor` runs afterwards.

## Overview

1. The client opens a WebSocket at `ws://<host>:<port>/v1/ws` (the host and port from pairing; 7878 by default) and sends `hello`. The HTTP routes are under `http://<host>:<port>`. An IPv6 host is written in brackets in these URLs.
2. The server answers `welcome`, which lists the models it runs and the device's unfinished jobs.
3. The client submits a whole book: `job.open`, one `job.chapter` per chapter, then `job.close`. The server answers `job.accepted`.
4. The server synthesizes in the background (a Postgres queue that survives restarts) and sends throttled `job.progress`.
5. Each finished chapter is **pushed**: `chapter.begin`, one binary frame per sentence, then `chapter.end`.
6. The client stores the audio and sends `chapter.ack`. The server marks the chapter delivered and **deletes its text**.
7. If the connection drops, nothing is lost. On the next `hello` the server resends every chapter that was not acked, and it continues working while no client is connected.

Control messages are UTF-8 JSON **text** frames, and each one is an object with a `type` field. Audio travels in **binary** frames (see "ABK2 frames"). Unknown fields are ignored, so a newer client can add fields. An unknown `type` gets `error{bad_message}`.

Indexes are 0-based. `chapter` is the chapter's position in the book. `idx` is the sentence's position within its chapter and restarts at 0 in every chapter.

## Connection and authentication

- The first message must be `hello`, within **5 s** (`server.helloTimeout`). Otherwise the server sends `error{hello_timeout}` and closes.
- `token` identifies the device. The phone gets it by pairing (see "Pairing"); `abook-voice device add <name>` also makes one, for development. The server stores only the token's SHA-256. A wrong token gets `error{unauthorized}`. **`unauthorized` (and HTTP 401) means the token is dead**, for example because the device was removed while it was offline: the client drops the token and pairs again. `revoked` is the same thing, sent to a connection that is open when the device is removed.
- `formats` lists the audio formats the client can store, in order of preference. If it does not contain the server's format (`audio.format`, `aac` by default), the server sends `error{unsupported_format}`. The server stores one format and never transcodes.
- There is **one connection per device**. A new `hello` with the same token closes the older connection with `error{replaced}`.
- **Revocation.** Removing a device closes its open connection at once with `error{revoked}` (at the latest after `server.sweepEvery`, 5 s, if the server missed the database notification).
- There are at most `limits.maxConnections` (4) authenticated connections. A further one gets `error{busy}`.
- The server pings every 30 s. A client that stops answering is disconnected; its work and its undelivered chapters stay.
- One message may be at most `limits.maxMessageBytes` (16 MiB). A larger one closes the connection with WebSocket status 1009, without an `error` message. Resending the same chapter would fail again, so a client checks the size of each `job.chapter` against `welcome.limits.maxMessageBytes` before sending it, and synthesizes a chapter that is too big itself. Until `hello` succeeds the limit is 4 KiB.
- The server does not negotiate WebSocket compression (permessage-deflate). The audio is compressed already.
- **Before the upgrade**, the server checks the client address and its rate (see "Network guards" under HTTP). A refused upgrade gets an HTTP answer with a JSON body `{"error":"<code>"}`, not a WebSocket `error`:
  - 403 `forbidden`: the client address is not private. Retrying does not help.
  - 429 `rate_limited`, with `Retry-After` in seconds: wait at least that long before dialing again.
  - A client should send `Authorization: Bearer <token>` on the upgrade request too (`hello` still carries the token). With a valid token the per-IP limit never refuses the upgrade, so another host behind the same NAT cannot lock the device out.
  - 503 `busy` (too many sockets still in `hello`), `shutting_down` or `no_database`: retry with backoff.

#### Close status

Every `error` that closes the connection is followed by a WebSocket close with status **1008** (policy violation) and the error code as the close reason, so a client that missed the `error` frame can still branch on the reason. Other closes:

| Status | When | Client action |
| --- | --- | --- |
| 1008 | `unauthorized`, `revoked` | drop the token, pair again; never reconnect automatically |
| 1008 | `unsupported_protocol`, `unsupported_format`, `bad_hello` | a client bug or version mismatch; do not reconnect, show it |
| 1008 | `replaced` | another connection of this device took over; do not reconnect in a loop |
| 1008 | `busy`, `hello_timeout`, `internal` | reconnect with backoff |
| 1009 | a message over the read limit | do not resend that message (see above) |
| 1001 | the server shuts down, or the client stopped answering pings | reconnect with backoff |
| 1011 | a server-side write or push failure | reconnect with backoff |
| 1006 | the connection dropped without a close | reconnect with backoff |

### hello (client → server)

```json
{"type":"hello","token":"<base64url>","deviceId":"pixel-7","client":"abook-android/0.9","protocol":1,"formats":["aac","pcm16"]}
```

`deviceId` and `client` are informational only. `protocol` must be `1`; any other value gets `error{unsupported_protocol}`.

### welcome (server → client)

```json
{"type":"welcome","server":"abook-voice/0.6.0","protocol":1,"format":"aac","chaptersInFlight":2,
 "limits":{"maxSentenceChars":400,"maxJobSentences":30000,"maxActiveJobs":4,"maxMessageBytes":16777216,"maxJobsPerHour":30},
 "models":[{"id":"kokoro-v1_0-int8","kind":"kokoro","app":"kokoro","voices":[{"key":"af_heart","name":"Kokoro · Heart","languages":["en-US"],"sampleRate":24000}]}],
 "jobs":[{"jobId":"…","bookId":"…","model":"kokoro-v1_0-int8","voice":"af_heart","status":"queued","done":120,"total":300,"undeliveredChapters":[0,1]}]}
```

| Field | Meaning |
| --- | --- |
| `format` | the format every frame uses (`aac` or `pcm16`) |
| `chaptersInFlight` | how many chapters the server pushes before it waits for an ack |
| `limits` | the limits below; `maxJobsPerHour` counts every job the device created in the last hour, cancelled ones included |
| `models` | only models that are installed and loaded, so `job.open` will accept them; `app` is the ABook short name (`kokoro`, `piper`) when the model has one |
| `jobs` | the device's jobs that are not cancelled and still have unfinished synthesis or undelivered chapters |
| `jobs[].model`, `jobs[].app` | the server model id, and its app name while that model is loaded (omitted otherwise) |
| `jobs[].status` | `open` (upload not finished), `queued` (synthesizing) or `done` |
| `jobs[].undeliveredChapters` | settled (`ready` or `failed`) chapters not yet acked; the server pushes them next |

## Submitting a job

```json
{"type":"job.open","jobId":"<uuid>","bookId":"<uuid>","model":"kokoro","voice":"af_heart","lang":"en-US","priority":"prepare","chapterCount":2}
{"type":"job.chapter","jobId":"<uuid>","chapter":0,"sentences":[{"idx":0,"text":"…"},{"idx":1,"text":"…"}]}
{"type":"job.chapter","jobId":"<uuid>","chapter":1,"sentences":[…]}
{"type":"job.close","jobId":"<uuid>"}
```

The client may send all of these without waiting for a reply.

- **`jobId`** is chosen by the client and must be a **random UUID** in canonical form (`8-4-4-4-12` hex digits, either case); anything else gets `error{bad_message}` **without** a `jobId` field, so the client validates ids before sending. The server never changes it: every message and frame echoes it byte for byte. The client keeps, for each job it submitted, `jobId → (bookId, model app name, voice)` and the full text until `job.accepted`, so it can name the cache folder and re-upload after a reconnect.
- **`model`** is a model `id` from `welcome.models`, or its `app` name (`kokoro`, `piper`) when exactly one loaded model has it. If the model is not loaded the reply is `error{unknown_model}`, and if the voice does not exist the reply is `error{unknown_voice}`. In both cases the job is not created.
- **`priority`** is `now`, `soon` or `prepare` (the default).
- **`chapterCount`** must be at least 1. Each `job.chapter` needs `0 ≤ chapter < chapterCount`. A chapter that is never sent counts as empty.
- **Sentences** must be the **exact strings the client segmented**, because the client's cache key is the SHA-1 of the exact UTF-8 text. The server never re-segments, trims or normalizes text.
  - `idx` must run `0..n-1` in order.
  - Each text must be non-empty, valid UTF-8 and free of NUL.
  - Each text may be at most `maxSentenceChars` long, counted in **UTF-16 code units** (JavaScript's `String.length`).
  - A job may have at most `maxJobSentences` sentences in total.
  - A violation gets `error{invalid_job}`, and the whole job is cancelled, which deletes its text. The error names only the chapter and idx, never the text.
- **Limit on active jobs.** A device may have at most `maxActiveJobs` jobs that are `open` or `queued`. One more gets `error{too_many_jobs}`.
- **Limit on new jobs.** A device may create at most `maxJobsPerHour` jobs per hour, cancelled ones included. One more gets `error{rate_limited}`. The window slides, so a slot frees when the oldest job of the past hour ages out: the client retries later, at most an hour later. A `job.open` for a job that already exists is not counted.
- **A refused `job.open`** (`bad_message`, `unknown_model`, `unknown_voice`, `too_many_jobs`, `rate_limited`) creates nothing. Every `job.chapter` and `job.close` the client already pipelined for that `jobId` then gets `error{not_found}`; the client ignores those. It may submit the whole job again later with the same `jobId`.

### Idempotency

Every step can be repeated, so a client that loses the connection mid-upload simply starts again from `job.open`:

- `job.open` with a known `jobId` does not create a new job. If that job is already closed, the server answers `job.accepted` at once.
- A chapter that was already stored is ignored, and so is any chapter sent to a job that is already closed.
- `job.close` on a closed job answers `job.accepted` again.
- A `jobId` that belongs to another device gets `error{not_found}`.

### job.accepted (server → client)

```json
{"type":"job.accepted","jobId":"<uuid>","total":300}
```

`total` is the number of sentences in the job. A job with no sentences is `done` at once.

## Progress

```json
{"type":"job.progress","jobId":"<uuid>","chapter":1,"chapterDone":12,"chapterTotal":40,"done":52,"total":300,"rtf":0.25}
```

- It is sent at most every 500 ms per job (`server.progressEvery`), plus once whenever a chapter settles.
- `done` and `chapterDone` count sentences that have audio; failed sentences are not counted (they arrive as `sentence.error` in the chapter push), so `done` can stay below `total`.
- `rtf` is the real-time factor of the last synthesis, where `0.25` means 4× faster than speech. A sentence served from the server's cache reports `0`.
- Progress is a hint: it is not resent after a reconnect, where `welcome.jobs` gives the state instead.

```json
{"type":"job.done","jobId":"<uuid>","status":"done"}
```

`status` is always `done` in v1. A cancelled job (by `job.cancel` or by `invalid_job`) sends nothing more and disappears from `welcome.jobs`.

`job.done` means synthesis has finished; some chapters may still be waiting to be pushed. The client's work on a job is finished when it has received `job.done` (or seen `status:"done"` in `welcome`) **and** it has acked every chapter.

## Chapter push

When a chapter settles, the server pushes it to the device's connection. At most `chaptersInFlight` (2) chapters are pushed but not yet acked; the next one waits for an ack. Chapters go out in the order they settled. `job.priority` makes a chapter settle sooner.

```json
{"type":"chapter.begin","jobId":"<uuid>","chapter":0,"sentences":2}
<binary ABK2 frame, idx 0>
{"type":"sentence.error","jobId":"<uuid>","chapter":0,"idx":1,"code":"engine"}
{"type":"chapter.end","jobId":"<uuid>","chapter":0,"status":"ready","frames":1,"failed":1}
```

- Between `chapter.begin` and `chapter.end`, there is exactly one item per sentence, in `idx` order: either a binary frame or a `sentence.error`. Frames of the same chapter are never interleaved with another chapter's.
- `sentence.error.code` is a synthesis error (`unknown_voice`, `empty_text`, `engine`, `timeout`, `audio`, `cache`, `panic`, `crashed`, `no_text`), or `audio_missing` when the stored audio cannot be read. The client should synthesize those sentences itself.
- In `chapter.end`, `status` is `ready`, or `failed` when no sentence of the chapter succeeded. A failed chapter is pushed too (errors only) and must be acked like any other.
- Other messages (progress, replies) may arrive between the frames of a chapter.

### ABK2 frames

Each frame is one binary WebSocket message holding the audio of one sentence. All integers are **little-endian**.

| Offset | Size | Field | Notes |
| --- | --- | --- | --- |
| 0 | 4 | magic | ASCII `ABK2` |
| 4 | 1 | jobLen | 1..255 |
| 5 | jobLen | jobId | UTF-8 |
| +0 | 4 | chapter | u32 |
| +4 | 4 | idx | u32 |
| +8 | 20 | textSha1 | SHA-1 of the exact UTF-8 sentence text |
| +28 | 4 | durationMs | u32, `floor(samples · 1000 / rate)` |
| +32 | 4 | rate | u32, sample rate in Hz |
| +36 | 1 | format | `1` = pcm16 (raw s16le mono), `2` = aac (a complete AAC-LC mono `.m4a`) |
| +37 | 4 | len | u32, length of `data`; the frame ends exactly after it |
| +41 | len | data | the audio |

`rate` is always the voice's `sampleRate` from `welcome.models`: the server never resamples.

For format `2`, `textSha1` and `durationMs` give ABook's cache file name directly: `audio/<bookId>/<app>-<voice>/<hex(textSha1)>_<durationMs>.m4a`, where the data is the whole file. Format `1` is raw PCM: a client that stores `.m4a` must encode it first (keeping `durationMs`). ABook asks for `formats:["aac"]` only.

- **Identical sentences** share one audio file.
- **Storing.** Write through a temporary file and rename it. Delete any other `<sha1>_*.m4a` of the same text in that folder (for example one the phone synthesized itself, with a different length): the server's file replaces it.
- **Checking.** A client checks that `textSha1` equals the SHA-1 of the UTF-8 bytes of the text it sent for `(chapter, idx)`. On a mismatch it does not store that frame and treats the sentence as failed, then acks the chapter as usual. A mismatch means the texts differ on the two sides, so a resend would not help.
- **Well-formed text.** Text must be well-formed UTF-16 before it is sent (no lone surrogate, for example from a cut in the middle of a surrogate pair): JSON turns a lone surrogate into U+FFFD, and its SHA-1 then differs from the phone's.

## chapter.ack (client → server)

```json
{"type":"chapter.ack","jobId":"<uuid>","chapter":0}
```

Send it only after **every** file of the chapter is safely stored. Every pushed chapter needs an ack, including an empty one (`sentences:0`, a chapter that was never uploaded) and a `failed` one. The server then marks the chapter delivered and deletes its text from the database, and pushes the next chapter.

- An ack for a chapter that is already delivered does nothing.
- An ack for a chapter that has not settled is ignored.
- A chapter that is never acked is pushed again after every reconnect. After `maintenance.jobRetention` (30 days) its text is deleted, but its audio stays, so a late ack still works.

## Other client messages

```json
{"type":"job.cancel","jobId":"<uuid>"}
{"type":"job.priority","jobId":"<uuid>","chapter":7,"priority":"now"}
```

- `job.cancel` stops a job and deletes all its text. A sentence already being synthesized finishes, but is not sent. Nothing more of a cancelled job is pushed, not even chapters that settled before the cancel.
- `job.priority` moves one chapter ahead of the job's own priority, for example when the user opens it.
- Neither message gets a reply on success. An unknown job gets `error{not_found}`.

## Errors

```json
{"type":"error","code":"unknown_model","message":"model xtts is not loaded","jobId":"<uuid>"}
```

| Code | Closes | When |
| --- | --- | --- |
| `hello_timeout` | yes | no `hello` within 5 s |
| `bad_hello` | yes | the first message is not a valid `hello` |
| `unauthorized` | yes | unknown token |
| `unsupported_protocol` | yes | `protocol` is not 1 |
| `unsupported_format` | yes | `formats` lacks the server's format |
| `replaced` | yes | the same device connected again |
| `busy` | yes | too many connections |
| `revoked` | yes | the device was removed (`abook-voice device remove`); its token no longer works, so the phone pairs again |
| `internal` | during `hello` only | a server-side failure (database); retry later. During `hello` (the token could not be checked) it closes the connection; afterwards it does not |
| `unknown_model` | no | the model is not loaded |
| `unknown_voice` | no | the model has no such voice |
| `too_many_jobs` | no | `maxActiveJobs` reached |
| `rate_limited` | no | `maxJobsPerHour` reached; nothing was created |
| `invalid_job` | no | bad indexes, text or limits; the job is cancelled |
| `not_found` | no | unknown job, or a job of another device |
| `bad_message` | no | malformed JSON, unknown `type` or bad field values |

`message` is for people and may change; clients branch on `code`. No error ever contains sentence text.

## HTTP

Every route except `/healthz` and `POST /v1/pair` needs `Authorization: Bearer <token>` (the same token as `hello`).

| Route | Result |
| --- | --- |
| `GET /healthz` | `{"status":"ok","version","checks":{"<name>":"ok"},"time"}`, or 503 with `"status":"degraded"` and `"error"` for each failing check (the details are only logged) |
| `POST /v1/pair` | exchanges a pairing code for a device token; see "Pairing" |
| `GET /v1/models` | `{"models":[…]}`, as in `welcome.models` |
| `POST /v1/synthesize` | body `{"model","voice","text","lang"}`, returns `audio/wav` (PCM16 mono at the model's rate); the text follows the sentence rules above |
| `GET /v1/jobs` | `{"jobs":[{"jobId","bookId","model","voice","status","done","total","chapters":{"pending":n,"ready":n,…}}]}` for the caller's device. `status` is `open`, `queued`, `done` or `cancelled` (cancelled jobs stay listed until the retention purge). The `chapters` keys are chapter statuses: `pending`, `synth`, `ready`, `delivered`, `failed`; a status with no chapter is omitted |

Errors are `{"error":"<code>"}`: 401 `unauthorized`; 403 `forbidden` and 429 `rate_limited` (see below); 400 `bad_message`, `invalid_text` or `empty_text`; 404 `unknown_model` or `unknown_voice`; 413 `too_large` (the body is capped at 64 KiB); 500 `engine` or `audio`; 503 `timeout`, `internal` or `no_database` (the server runs without a database). The `/v1/synthesize` audio is normalized like queued audio and never cached.

### Pairing

1. On the PC, `abook-voice pair` (`./dev.sh pair`) creates a **6-digit code** and shows it with a QR code of
   ```
   abook://voice-server?host=192.168.1.10&port=7878&code=042137
   ```
   `host` is the PC's LAN IP (`HOST_LAN_IP`), a percent-encoded IP literal: IPv4, or IPv6 without brackets (`fd00%3A%3A1`), which the client brackets when it builds a URL. `port` is the published port. `code` keeps its leading zeros, so the client treats it as a string. Parameters may come in any order. The code is stored only as a hash.

   The deep link can be fired by any web page, so the phone shows the host and asks the user to confirm before pairing, refuses a host that is not a private address, and never logs the link (it holds the code).
2. The phone scans the QR code (or the user types host, port and code) and sends:
   ```json
   POST /v1/pair
   {"code":"042137","name":"Pixel 7"}
   ```
   `code` is exactly six ASCII digits; `name` is 1..100 Unicode code points after trimming whitespace, valid UTF-8 without NUL, and labels the device in `abook-voice device list`.
3. The server answers once:
   ```json
   {"token":"<base64url>","deviceId":"<uuid>","server":"abook-voice/0.7.0","protocol":1}
   ```
   The phone keeps `token` in private storage (never in a backup) and sends it in `hello` and as `Bearer`. It is never shown again.

Rules:
- A code works **once** and expires after **5 minutes**. Only one code exists at a time: running `pair` again replaces it.
- After **5 wrong codes in total** (from any client) the pending code is burned, and the owner runs `pair` again.
- `POST /v1/pair` is also limited to `limits.pairPerMinute` (5) per client IP, besides the general IP limit.
- Errors: 400 `bad_message` (bad JSON, body over 1 KiB, bad name); 401 `invalid_code` (malformed, wrong, expired, used or burned: the client cannot tell which); 429 `rate_limited`; 503 `internal` or `no_database`. A malformed code does not count towards the 5.
- Removing a device (`abook-voice device remove <id>`) invalidates its token at once.

### Network guards

These apply to every request, `/v1/ws` upgrades included, before authentication:

- **Private addresses only.** A client whose TCP peer address is not loopback, RFC 1918 (`10/8`, `172.16/12`, `192.168/16`), link-local or IPv6 unique local (`fc00::/7`) gets 403 `forbidden`, on every route including `/healthz`. `X-Forwarded-For` is ignored. The operator can turn the check off with `server.allowPublicClients`.
- **Rate limit per client IP.** `/v1/*` requests and `/v1/ws` upgrades share one token bucket per IP: `limits.ipBurst` (20) at once, refilled at `limits.ipRate` (1) per second. Over it, the answer is 429 `rate_limited` with `Retry-After` in seconds. `/healthz` is not limited.
- **A valid token passes an empty bucket.** When a client's bucket is empty, a request whose `Authorization: Bearer` token is valid is served anyway (only then is the token looked up). Behind Docker Desktop's NAT every client may reach the server from the same address and share one bucket; this keeps an unauthenticated host from starving a paired device. `POST /v1/pair` has no token, so a hostile host can still delay pairing.
- IPv6 clients are limited per `/64`.


# Work queue (S5)

A closed job (`job.close`, status `queued`) is synthesized in the background by `internal/scheduler`. Its state lives in Postgres, so a restart picks up where the last run stopped.

## How a sentence moves

```
pending ──claim──▶ synth ──▶ done                 (audio in the cache, counted once)
   ▲                 │
   └──retry──────────┤        not_before = now + retryBase·2^(attempt-1)
                     └──▶ failed                  (text purged, error_code set)
```

- **Claim.** A short transaction ranks the chapters that have claimable work, then locks the lowest pending sentence of the best one with `FOR UPDATE … SKIP LOCKED`. It sets `status = 'synth'` and `attempts + 1`. Synthesis runs outside any transaction. On a 30k-sentence job a claim takes about 1.4 ms and a completion about 2.5 ms.
- **Order.** Lowest priority first (`now` 0, `soon` 1, `prepare` 2; a chapter boost overrides the job's), then the oldest job, then reading order. Each model has `instances` workers, and they only take that model's jobs.
- **Cache first.** Before synthesizing, the worker looks in the audio cache under the key `sha256(model, rev, voice, format, profile, text)`. On a hit it records the sentence with no synthesis.
- **Fencing.** Complete, retry, fail and release apply only while the row is still `synth` with the same `attempts`. A cancelled job, a recovered claim or a stale worker therefore records nothing.
- **Settling.** When a chapter's last sentence finishes, the chapter becomes `ready`, or `failed` if none of its sentences succeeded. When the job has no work left it becomes `done`. Each of these happens exactly once, because completions of a job are serialized on the job row.
- **Errors.** `unknown_voice`, `empty_text`, `unknown_model` and `no_text` fail at once. `engine`, `timeout`, `audio`, `cache` and `panic` are retried until `queue.maxAttempts`.

## Restart and shutdown

- **Graceful stop** (SIGTERM): finished audio is still recorded, and an interrupted sentence goes back to `pending` without using up an attempt.
- **Crash** (`docker compose kill`, power loss): at the next start, `RecoverClaims` puts every `synth` row back to `pending`. A row that has already used `maxAttempts` is failed instead (`crashed`), so a sentence that kills the process cannot loop forever.
- **One scheduler per database.** The NOTIFY connection holds the advisory lock `0x61627673` until every worker has stopped. A second server on the same database serves HTTP but starts no workers. If that connection drops, the workers stop claiming until a reconnect takes the lock again. If another server took it meanwhile, this server stops its workers. Sentences already under synthesis finish during that window, and fencing keeps them from being recorded twice.
- **A crash counts against every claim in flight**, not only the one that caused it: with several workers, the neighbours of a sentence that kills the process also use an attempt. Three crashes in a row fail them as `crashed`.

## Text that would otherwise stay

The daily purge (`maintenance.jobRetention`, 30 days by default) also:

- cancels a `queued` job with no progress for that long (its model was removed, so it can never run) and purges its text;
- purges the text of `ready` chapters the phone never acked. Their audio stays, so a late ack still works.

## Wake-ups

`CloseJob`, `BoostChapter`, a released claim and recovery all send `NOTIFY abv_queue`. `db.Listener` holds one dedicated connection, reconnects with backoff and wakes the idle workers. Retries waiting for `not_before`, and notifications missed during a reconnect, are covered by polling every `queue.pollInterval`.

## Settings (`queue:` in config.yaml)

| Key | Default | Env |
| --- | --- | --- |
| `maxAttempts` | 3 | `ABV_QUEUE_MAX_ATTEMPTS` |
| `retryBase` | 5s | `ABV_QUEUE_RETRY_BASE` |
| `pollInterval` | 5s | `ABV_QUEUE_POLL_INTERVAL` |
| `synthTimeout` | 2m | `ABV_QUEUE_SYNTH_TIMEOUT` |

## Trying it without the phone

The reference client (`abook-voice client`, S6) talks to `/v1/ws` as the phone will. It reads a text file from `./out`, with one sentence per line and a blank line between chapters, and never prints the text.

```sh
./dev.sh up
./dev.sh device add laptop            # prints a token once
ABV_TOKEN=<token> ./dev.sh client -f book.txt -m kokoro -v af_heart
docker compose kill server           # mid-job; the client keeps retrying
./dev.sh up                          # the client resumes and finishes
```

`./dev.sh e2e` automates this with the fake engine, killing the client and the server mid-job. The queue-level version of the check is `TestCrashMidJobThenRestartFinishesWithoutDuplicates` in `internal/scheduler/crash_test.go`, and the protocol-level one is `TestClientGetsEveryChapterAcrossRestarts` in `internal/client/e2e_test.go`.

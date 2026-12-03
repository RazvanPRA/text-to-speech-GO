# Research notes for S1–S3 (collected 2026-12-03)

## sherpa-onnx-go v1.13.8 in Docker (S3)
- `require github.com/k2-fsa/sherpa-onnx-go v1.13.8`, imported as `sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"`. It pulls in `sherpa-onnx-go-linux v1.13.8`, which holds the cgo code. **v2.x exists upstream (with a `/v2` path and no espeak-ng), so always pin, never `@latest`.**
- cgo on linux/amd64 is glibc only (`!musl`, so no Alpine). It links shared libraries: `-lsherpa-onnx-c-api -lonnxruntime`, with an rpath into the module cache.
- Runtime image: copy `libsherpa-onnx-c-api.so` and `libonnxruntime.so` from
  `$(go list -m -f '{{.Dir}}' github.com/k2-fsa/sherpa-onnx-go-linux)/lib/x86_64-unknown-linux-gnu/`
  into `/opt/sherpa-onnx/lib` and set `LD_LIBRARY_PATH=/opt/sherpa-onnx/lib`. Check the result with `ldd`.
- API:
  - `OfflineTtsKokoroModelConfig{Model, Voices, Tokens, DataDir, DictDir, Lexicon, Lang; LengthScale}`
  - `OfflineTtsVitsModelConfig{Model, Lexicon, Tokens, DataDir; NoiseScale, NoiseScaleW, LengthScale; DictDir}`
  - `OfflineTtsModelConfig{Vits, Matcha, Kokoro, Kitten, ...; NumThreads; Debug; Provider}`
  - `OfflineTtsConfig{Model; RuleFsts, RuleFars; MaxNumSentences; SilenceScale}`
  - `NewOfflineTts` returns **nil** on failure. `DeleteOfflineTts` is mandatory. `Generate(text, sid, speed)` returns `*GeneratedAudio{Samples []float32, SampleRate int}` or nil.
- Parity with the phone (`NeuralModels.kt`):
  - Kokoro: model.int8.onnx, voices.bin, tokens.txt, lexicon-us-en.txt, espeak-ng-data, Lang "en-us".
  - Piper: en_US-lessac-medium.onnx, tokens.txt, espeak-ng-data.
  - Both: NumThreads 2, Provider cpu, MaxNumSentences 1. Set noise 0.667, noiseW 0.8 and length 1.0 explicitly. Speed is 1.0.

## Model pins (S2), identical to ABook `scripts/fetch-tts-model.js`
| id | archive | sha256 (archive) | keep |
| --- | --- | --- | --- |
| kokoro-v1_0-int8 | `https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/kokoro-int8-multi-lang-v1_0.tar.bz2` | `72c347230107ef8a31098ec4d468a605244beef5f1ed00db97efa13518800653` | model.int8.onnx, voices.bin, tokens.txt, lexicon-us-en.txt, espeak-ng-data |
| piper-lessac-medium | `https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/vits-piper-en_US-lessac-medium.tar.bz2` | `9e3febfacf0abf4270172d2958bcec246032b7e88efc2720840cc80c93de334e` | en_US-lessac-medium.onnx, tokens.txt, espeak-ng-data |

- Kokoro v1.0 has 54 speakers: af_bella=2, af_heart=3, am_fenrir=14, am_michael=16. Do **not** use v0_19 (11 speakers) or v1_1 (103 speakers, different sids).
- Per-file sha256 values for Kokoro: model.int8.onnx `75635ea3b85a32d00094dcdd61a258aba87c160f7c264c304a7b3ae9d734195e`, voices.bin `1c5a5b983d3d50d8586d437a51f3faa2da7919ce76a013c081e65671a3447c29`.
- So the manifest needs **archive fetch + tar.bz2 extraction + a `keep` list**, not one URL per file.

## Versions (S0/S1)
goose v3.30.2, sqlc v1.31.1 (image `sqlc/sqlc:1.31.1`), pgx v5.13.0, golangci-lint v2.15.0 (config `version: "2"`), `golang:1.26.11-bookworm`.

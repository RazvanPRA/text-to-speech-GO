#!/usr/bin/env bash
# Pull one sentence the phone prepared (ABook AudioCache) and store it as a
# parity reference for internal/engine/sherpa TestParityWithPhone.
#
#   scripts/parity-pull.sh <name> <model-id> <voice> <sentence.txt> [phone-file.m4a]
#
#   name          a short label, e.g. heart1
#   model-id      kokoro-v1_0-int8 | piper-lessac-medium
#   voice         af_heart | af_bella | am_michael | am_fenrir | lessac
#   sentence.txt  the exact sentence (UTF-8, one line); its SHA-1 is the cache key
#   phone-file    optional: an .m4a already copied from the phone. Without it the
#                 file is read with `adb exec-out run-as com.abook`, which needs a
#                 debuggable (debug) build of ABook.
#
# Output goes to internal/engine/sherpa/testdata/parity/ (gitignored, because
# the .txt holds book text). Then run: ./dev.sh test -run Parity ./internal/engine/sherpa/
set -euo pipefail
cd "$(dirname "$0")/.."

[ $# -ge 4 ] || { sed -n '2,16p' "$0"; exit 2; }
name=$1 model=$2 voice=$3 textfile=$4 phonefile=${5:-}
# Everything below ends up in paths, JSON and a shell command on the phone:
# accept only plain identifiers.
safe='^[a-zA-Z0-9_.-]+$'
[[ $name =~ ^[a-zA-Z0-9_-]+$ ]] || { echo "name: letters, digits, _ and - only"; exit 2; }
[[ $model =~ $safe && $model != *..* ]] || { echo "model: plain id only"; exit 2; }
[[ $voice =~ ^[a-z0-9_-]+$ ]] || { echo "voice: lowercase letters, digits, _ and - only"; exit 2; }
manifest="models/$model/model.yaml"
[ -f "$manifest" ] || { echo "unknown model $model"; exit 2; }
grep -Eq "key: +$voice *," "$manifest" || { echo "$model has no voice $voice"; exit 2; }
app=$(sed -n 's/^appModel: *\([a-z0-9_-]*\).*/\1/p' "$manifest")
[[ $app =~ ^[a-z0-9_-]+$ ]] || { echo "$manifest has no appModel"; exit 2; }

out=internal/engine/sherpa/testdata/parity
mkdir -p "$out"
# The phone hashes the sentence without a trailing newline; drop CRs too.
text=$(tr -d '\r' < "$textfile")
printf '%s' "$text" > "$out/$name.txt"
sha=$(sha1sum "$out/$name.txt" | cut -d' ' -f1)
echo "sentence sha1=$sha len=${#text} -> cache folder $app-$voice"

if [ -z "$phonefile" ]; then
  command -v adb >/dev/null || { echo "adb not found: pass the .m4a as the 5th argument"; exit 1; }
  # adb joins its arguments and the device shell parses them again, so send one
  # pre-quoted command string. app, voice and sha are validated identifiers.
  remote=$(adb exec-out "run-as com.abook sh -c 'ls files/audio/*/$app-$voice/${sha}_*.m4a 2>/dev/null | head -n 1'" | tr -d '\r')
  if [[ ! $remote =~ ^files/audio/[A-Za-z0-9._-]+/[a-z0-9_-]+/[0-9a-f]{40}_[0-9]+\.m4a$ ]]; then
    echo "not found on the phone. Either the sentence was not prepared with $app-$voice,"
    echo "the text differs from the app's segmentation, or the app is a release build (run-as needs debug)."
    exit 1
  fi
  phonefile="$out/$name.m4a"
  adb exec-out "run-as com.abook cat '$remote'" > "$phonefile"
  [ -s "$phonefile" ] || { echo "pulled an empty file"; rm -f "$phonefile"; exit 1; }
  base=$(basename "$remote")
else
  cp "$phonefile" "$out/$name.m4a"
  base=$(basename "$phonefile")
fi
ms=$(echo "$base" | sed -n 's/^[0-9a-f]\{40\}_\([0-9]*\)\.m4a$/\1/p')
[ -n "$ms" ] || ms=0
case "$base" in "${sha}"_*) ;; *) echo "warning: file name does not start with the sentence sha1 ($sha)";; esac

# Decode with the toolbox's ffmpeg (paths are relative to the repo = /src).
docker compose --profile tools run --rm -T --no-deps tools \
  ffmpeg -v error -y -i "$out/$name.m4a" -ac 1 -c:a pcm_s16le "$out/$name.wav"
printf '{"model":"%s","voice":"%s","phoneMs":%s}\n' "$model" "$voice" "$ms" > "$out/$name.json"
echo "reference $out/$name.{json,txt,wav} (phone ${ms} ms)"

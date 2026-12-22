#!/usr/bin/env bash
set -euo pipefail

TASK_ID="${TASK_ID:-task-local}"
TASK_KIND="${TASK_KIND:-ping}"
if [[ -z "${TASK_PAYLOAD_JSON:-}" ]]; then
  TASK_PAYLOAD_JSON='{}'
fi
RESULT_GCS_URI="${RESULT_GCS_URI:-}"

TMPDIR=$(mktemp -d /tmp/gd-worker.XXXXXX)
trap 'rm -rf "$TMPDIR"' EXIT

upload_gcs() {
  local src_file="$1"
  local gs_uri="$2"
  local mime="$3"
  if [[ "$gs_uri" != gs://* ]]; then
    echo "invalid gs uri: $gs_uri" >&2
    return 1
  fi
  local rest="${gs_uri#gs://}"
  local bucket="${rest%%/*}"
  local object="${rest#*/}"
  python3 - "$src_file" "$bucket" "$object" "$mime" << 'PYEOF'
import json, sys, urllib.parse, urllib.request
src, bucket, obj, mime = sys.argv[1:5]
tok_req = urllib.request.Request(
    "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token",
    headers={"Metadata-Flavor": "Google"},
)
with urllib.request.urlopen(tok_req, timeout=5) as r:
    tok = json.loads(r.read().decode())["access_token"]
with open(src, "rb") as f:
    data = f.read()
url = f"https://storage.googleapis.com/upload/storage/v1/b/{urllib.parse.quote(bucket, safe='')}/o?uploadType=media&name={urllib.parse.quote(obj, safe='')}"
req = urllib.request.Request(url, data=data, method="POST", headers={"Authorization": f"Bearer {tok}", "Content-Type": mime})
with urllib.request.urlopen(req, timeout=120) as r:
    if r.status < 200 or r.status >= 300:
        raise RuntimeError(f"gcs upload failed: {r.status}")
PYEOF
}

download_gcs() {
  local gs_uri="$1"
  local dst_file="$2"
  local rest="${gs_uri#gs://}"
  local bucket="${rest%%/*}"
  local object="${rest#*/}"
  python3 - "$bucket" "$object" "$dst_file" << 'PYEOF'
import json, sys, urllib.parse, urllib.request
bucket, obj, dst = sys.argv[1:4]
tok_req = urllib.request.Request(
    "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token",
    headers={"Metadata-Flavor": "Google"},
)
with urllib.request.urlopen(tok_req, timeout=5) as r:
    tok = json.loads(r.read().decode())["access_token"]
url = f"https://storage.googleapis.com/storage/v1/b/{urllib.parse.quote(bucket, safe='')}/o/{urllib.parse.quote(obj, safe='')}?alt=media"
req = urllib.request.Request(url, headers={"Authorization": f"Bearer {tok}"})
with urllib.request.urlopen(req, timeout=180) as r, open(dst, "wb") as out:
    while True:
        chunk = r.read(1 << 20)
        if not chunk:
            break
        out.write(chunk)
PYEOF
}

RESULT_FILE="$TMPDIR/result.json"

case "$TASK_KIND" in
  ping)
    NODE_V=$(node --version 2>/dev/null || echo "missing")
    PY_V=$(python3 --version 2>/dev/null || echo "missing")
    FF_V=$(ffmpeg -version 2>/dev/null | head -n1 || echo "missing")
    GIT_V=$(git --version 2>/dev/null || echo "missing")
    GO_V=$(go version 2>/dev/null || echo "missing")
    jq -n \
      --arg task_id "$TASK_ID" \
      --arg kind "$TASK_KIND" \
      --arg node "$NODE_V" \
      --arg python "$PY_V" \
      --arg ffmpeg "$FF_V" \
      --arg git "$GIT_V" \
      --arg go "$GO_V" \
      '{status:"ok", task_id:$task_id, kind:$kind, tools:{node:$node, python:$python, ffmpeg:$ffmpeg, git:$git, go:$go}}' \
      > "$RESULT_FILE"
    ;;

  audio_slice)
    SRC_URI=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.source_gcs_uri // empty')
    OUT_PREFIX=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.output_gcs_prefix // empty')
    SEG_SECS=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.segment_seconds // 1200')
    if [[ -z "$SRC_URI" || -z "$OUT_PREFIX" ]]; then
      echo "audio_slice requires source_gcs_uri and output_gcs_prefix" >&2
      exit 2
    fi
    download_gcs "$SRC_URI" "$TMPDIR/input.mp3"
    mkdir -p "$TMPDIR/slices"
    ffmpeg -hide_banner -loglevel error -i "$TMPDIR/input.mp3" -f segment -segment_time "$SEG_SECS" -c copy "$TMPDIR/slices/part_%03d.mp3"
    SLICES_JSON="[]"
    shopt -s nullglob
    for f in "$TMPDIR"/slices/part_*.mp3; do
      base=$(basename "$f")
      dst="${OUT_PREFIX%/}/${base}"
      upload_gcs "$f" "$dst" "audio/mpeg"
      SLICES_JSON=$(echo "$SLICES_JSON" | jq --arg u "$dst" '. + [$u]')
    done
    shopt -u nullglob
    jq -n --arg task_id "$TASK_ID" --arg kind "$TASK_KIND" --argjson slices "$SLICES_JSON" \
      '{status:"ok", task_id:$task_id, kind:$kind, slices:$slices}' > "$RESULT_FILE"
    ;;

  web_snapshot)
    TARGET_URL=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.url // empty')
    if [[ "$TARGET_URL" != https://* ]]; then
      echo "web_snapshot requires an https:// url" >&2
      exit 2
    fi
    node - "$TARGET_URL" "$RESULT_FILE" "$TASK_ID" << 'NODEEOF'
const { chromium } = require('playwright');
const fs = require('fs');
(async () => {
  const [url, outPath, taskId] = process.argv.slice(2);
  const browser = await chromium.launch({ headless: true });
  try {
    const page = await browser.newPage();
    await page.goto(url, { waitUntil: 'domcontentloaded', timeout: 30000 });
    await page.waitForTimeout(1500);
    const title = await page.title();
    const text = await page.evaluate(() => (document.body ? document.body.innerText : '').slice(0, 12000));
    fs.writeFileSync(outPath, JSON.stringify({ status: 'ok', task_id: taskId, kind: 'web_snapshot', url, title, text }));
  } finally {
    await browser.close();
  }
})();
NODEEOF
    ;;

  agent_task)
    python3 /usr/local/bin/agent_runner.py "$RESULT_FILE"
    ;;

  video_keyframes)
    VIDEO_URL=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.video_url // empty')
    OUTPUT_GCS_PREFIX=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.output_gcs_prefix // empty')
    MAX_KEYFRAMES=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.max_keyframes // 12')
    SCENE_THRESHOLD=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.scene_threshold // 0.25')
    if [[ -z "$VIDEO_URL" || ! "$VIDEO_URL" =~ ^https:// ]]; then
      echo "video_keyframes requires an https:// video_url" >&2
      exit 2
    fi
    if [[ -z "$OUTPUT_GCS_PREFIX" || ! "$OUTPUT_GCS_PREFIX" =~ ^gs:// ]]; then
      echo "video_keyframes requires a gs:// output_gcs_prefix" >&2
      exit 2
    fi
    if ! [[ "$MAX_KEYFRAMES" =~ ^[0-9]+$ ]] || (( MAX_KEYFRAMES < 1 )); then
      MAX_KEYFRAMES=12
    elif (( MAX_KEYFRAMES > 24 )); then
      MAX_KEYFRAMES=24
    fi
    OUTPUT_GCS_PREFIX="${OUTPUT_GCS_PREFIX%/}"
    INPUT_MP4="$TMPDIR/input.mp4"
    # Strict size (500 MiB) and time (180s) ceiling; ephemeral file removed on container exit.
    curl -fsSL --max-time 180 --max-filesize 524288000 -o "$INPUT_MP4" "$VIDEO_URL"

    FRAMES_DIR="$TMPDIR/frames"
    mkdir -p "$FRAMES_DIR"
    SHOWINFO_LOG="$TMPDIR/showinfo.log"
    ffmpeg -hide_banner -loglevel info -i "$INPUT_MP4" \
      -vf "select='gt(scene,${SCENE_THRESHOLD})',scale='min(1280,iw)':-2,showinfo" \
      -vsync vfr -q:v 4 "$FRAMES_DIR/scene_%04d.jpg" 2>"$SHOWINFO_LOG" || true

    mapfile -t SCENE_FILES < <(find "$FRAMES_DIR" -maxdepth 1 -name 'scene_*.jpg' | sort)
    mapfile -t SCENE_TS < <(grep -oE 'pts_time:[0-9]+(\.[0-9]+)?' "$SHOWINFO_LOG" | sed 's/pts_time://' || true)

    SELECTED_FILES=()
    SELECTED_TS=()
    if (( ${#SCENE_FILES[@]} < 3 )); then
      # Fallback: extract evenly spaced frames across the recording duration.
      rm -f "$FRAMES_DIR"/scene_*.jpg
      DUR=$(ffprobe -v error -show_entries format=duration -of default=noprint_wrappers=1:nokey=1 "$INPUT_MP4" 2>/dev/null || echo "60")
      TARGET_N="$MAX_KEYFRAMES"
      if (( TARGET_N > 6 )); then
        TARGET_N=6
      fi
      FPS_EXPR=$(awk -v d="$DUR" -v n="$TARGET_N" 'BEGIN { if (d <= 0) d = 60; printf "%.6f", n / d }')
      ffmpeg -hide_banner -loglevel info -i "$INPUT_MP4" \
        -vf "fps=${FPS_EXPR},scale='min(1280,iw)':-2,showinfo" \
        -frames:v "$TARGET_N" -q:v 4 "$FRAMES_DIR/even_%04d.jpg" 2>"$SHOWINFO_LOG" || true
      mapfile -t SELECTED_FILES < <(find "$FRAMES_DIR" -maxdepth 1 -name 'even_*.jpg' | sort)
      mapfile -t SELECTED_TS < <(grep -oE 'pts_time:[0-9]+(\.[0-9]+)?' "$SHOWINFO_LOG" | sed 's/pts_time://' || true)
    elif (( ${#SCENE_FILES[@]} > MAX_KEYFRAMES )); then
      # Downsample evenly to stay bounded at <= MAX_KEYFRAMES.
      TOTAL=${#SCENE_FILES[@]}
      for (( i=0; i<MAX_KEYFRAMES; i++ )); do
        IDX=$(( i * (TOTAL - 1) / (MAX_KEYFRAMES - 1) ))
        SELECTED_FILES+=("${SCENE_FILES[$IDX]}")
        SELECTED_TS+=("${SCENE_TS[$IDX]:-0}")
      done
    else
      SELECTED_FILES=("${SCENE_FILES[@]}")
      SELECTED_TS=("${SCENE_TS[@]}")
    fi

    FRAMES_JSON="[]"
    for (( i=0; i<${#SELECTED_FILES[@]}; i++ )); do
      FPATH="${SELECTED_FILES[$i]}"
      TS="${SELECTED_TS[$i]:-0}"
      LABEL=$(printf "frame_%03d" $((i + 1)))
      GCS_URI="${OUTPUT_GCS_PREFIX}/${LABEL}.jpg"
      upload_gcs "$FPATH" "$GCS_URI" "image/jpeg"
      FRAMES_JSON=$(echo "$FRAMES_JSON" | jq -c \
        --arg uri "$GCS_URI" \
        --argjson ts "${TS:-0}" \
        --arg lbl "$LABEL" \
        '. + [{gcs_uri: $uri, timestamp_sec: $ts, label: $lbl}]')
    done

    jq -nc \
      --arg tid "$TASK_ID" \
      --argjson frames "$FRAMES_JSON" \
      '{status: "ok", task_id: $tid, kind: "video_keyframes", frames: $frames}' > "$RESULT_FILE"
    ;;

  *)
    echo "unsupported TASK_KIND: $TASK_KIND" >&2
    exit 2
    ;;
esac

cat "$RESULT_FILE"
if [[ -n "${LOCAL_RESULT_FILE:-}" ]]; then
  mkdir -p "$(dirname "$LOCAL_RESULT_FILE")"
  cp "$RESULT_FILE" "$LOCAL_RESULT_FILE"
fi
if [[ -n "$RESULT_GCS_URI" ]]; then
  upload_gcs "$RESULT_FILE" "$RESULT_GCS_URI" "application/json"
fi

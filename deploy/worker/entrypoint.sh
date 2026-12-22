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

  video_keyframes)
    VIDEO_URL=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.video_url // empty')
    OUTPUT_PREFIX=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.output_gcs_prefix // empty')
    MAX_KEYFRAMES=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.max_keyframes // 12')
    SCENE_THRESHOLD=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.scene_threshold // 0.25')
    if [[ -z "$VIDEO_URL" || "$VIDEO_URL" != https://* ]]; then
      echo "video_keyframes requires an https:// video_url" >&2
      exit 2
    fi
    if [[ -z "$OUTPUT_PREFIX" || "$OUTPUT_PREFIX" != gs://* ]]; then
      echo "video_keyframes requires a gs:// output_gcs_prefix" >&2
      exit 2
    fi
    if [[ "$MAX_KEYFRAMES" -lt 1 ]]; then MAX_KEYFRAMES=1; fi
    if [[ "$MAX_KEYFRAMES" -gt 24 ]]; then MAX_KEYFRAMES=24; fi

    INPUT_FILE="$TMPDIR/input.mp4"
    # Strict time (300s) and size (2 GiB) ceiling; ephemeral $TMPDIR is wiped on container exit.
    curl -fsSL --max-time 300 --max-filesize 2147483648 "$VIDEO_URL" -o "$INPUT_FILE"

    mkdir -p "$TMPDIR/scene" "$TMPDIR/selected"
    FFMPEG_LOG="$TMPDIR/ffmpeg_scene.log"
    ffmpeg -hide_banner -loglevel info -i "$INPUT_FILE" \
      -vf "select='gt(scene,${SCENE_THRESHOLD})',scale='min(1280,iw)':-2,showinfo" \
      -vsync vfr -q:v 3 "$TMPDIR/scene/frame_%04d.jpg" 2> "$FFMPEG_LOG" || true

    SELECTED_MANIFEST="$TMPDIR/selected_frames.json"
    python3 - "$INPUT_FILE" "$TMPDIR/scene" "$FFMPEG_LOG" "$TMPDIR/selected" "$MAX_KEYFRAMES" "$SELECTED_MANIFEST" << 'PYEOF'
import glob, json, os, re, shutil, subprocess, sys

input_mp4, scene_dir, log_path, out_dir, max_k, manifest_path = (
    sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4], int(sys.argv[5]), sys.argv[6]
)

scene_files = sorted(glob.glob(os.path.join(scene_dir, "frame_*.jpg")))
timestamps = []
if os.path.exists(log_path):
    with open(log_path, "r", errors="ignore") as f:
        for line in f:
            m = re.search(r"pts_time:([0-9]+(?:\.[0-9]+)?)", line)
            if m:
                timestamps.append(float(m.group(1)))

pairs = []
for idx, path in enumerate(scene_files):
    ts = timestamps[idx] if idx < len(timestamps) else float(idx)
    pairs.append((path, round(ts, 2), "scene_change"))

if len(pairs) < 3:
    dur_out = subprocess.check_output([
        "ffprobe", "-v", "error", "-show_entries", "format=duration",
        "-of", "default=noprint_wrappers=1:nokey=1", input_mp4
    ], text=True).strip()
    try:
        duration = float(dur_out)
    except ValueError:
        duration = 0.0
    fallback_count = min(max_k, 6)
    if duration > 1.0 and fallback_count > 0:
        pairs = []
        step = duration / (fallback_count + 1)
        for i in range(1, fallback_count + 1):
            ts = round(step * i, 2)
            dst = os.path.join(out_dir, f"frame_{i:04d}.jpg")
            subprocess.run([
                "ffmpeg", "-hide_banner", "-loglevel", "error",
                "-ss", str(ts), "-i", input_mp4,
                "-frames:v", "1", "-vf", "scale='min(1280,iw)':-2", "-q:v", "3", dst
            ], check=False)
            if os.path.exists(dst) and os.path.getsize(dst) > 0:
                pairs.append((dst, ts, "evenly_spaced"))
    else:
        selected = []
        for i, (src, ts, lbl) in enumerate(pairs[:max_k], start=1):
            dst = os.path.join(out_dir, f"frame_{i:04d}.jpg")
            shutil.copyfile(src, dst)
            selected.append((dst, ts, lbl))
        pairs = selected
else:
    if len(pairs) > max_k:
        idxs = [int(round(i * (len(pairs) - 1) / (max_k - 1))) for i in range(max_k)]
        pairs = [pairs[i] for i in idxs]
    selected = []
    for i, (src, ts, lbl) in enumerate(pairs, start=1):
        dst = os.path.join(out_dir, f"frame_{i:04d}.jpg")
        shutil.copyfile(src, dst)
        selected.append((dst, ts, lbl))
    pairs = selected

out = [{"file": os.path.basename(p), "timestamp_sec": ts, "label": lbl} for p, ts, lbl in pairs]
with open(manifest_path, "w") as f:
    json.dump(out, f)
PYEOF

    FRAMES_JSON="[]"
    while IFS= read -r row; do
      FNAME=$(echo "$row" | jq -r '.file')
      TS_SEC=$(echo "$row" | jq -r '.timestamp_sec')
      LABEL=$(echo "$row" | jq -r '.label')
      GS_URI="${OUTPUT_PREFIX%/}/${FNAME}"
      upload_gcs "$TMPDIR/selected/$FNAME" "$GS_URI" "image/jpeg"
      FRAMES_JSON=$(echo "$FRAMES_JSON" | jq \
        --arg uri "$GS_URI" \
        --argjson ts "$TS_SEC" \
        --arg lbl "$LABEL" \
        '. + [{gcs_uri: $uri, timestamp_sec: $ts, label: $lbl}]')
    done < <(jq -c '.[]' "$SELECTED_MANIFEST")

    jq -n --arg task_id "$TASK_ID" --arg kind "$TASK_KIND" --argjson frames "$FRAMES_JSON" \
      '{status:"ok", task_id:$task_id, kind:$kind, frames:$frames}' > "$RESULT_FILE"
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

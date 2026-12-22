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
    OUT_PREFIX=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.output_gcs_prefix // empty')
    MAX_KEYFRAMES=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.max_keyframes // 12')
    SCENE_THRESHOLD=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.scene_threshold // 0.25')
    if [[ "$VIDEO_URL" != https://* ]]; then
      echo "video_keyframes requires an https:// video_url" >&2
      exit 2
    fi
    if [[ "$OUT_PREFIX" != gs://* ]]; then
      echo "video_keyframes requires a gs:// output_gcs_prefix" >&2
      exit 2
    fi
    if (( MAX_KEYFRAMES < 1 )); then MAX_KEYFRAMES=12; fi
    if (( MAX_KEYFRAMES > 24 )); then MAX_KEYFRAMES=24; fi

    INPUT_MP4="$TMPDIR/input.mp4"
    # Strict 512 MiB size ceiling and 300s timeout; ephemeral $TMPDIR is discarded on exit.
    curl -fsSL --max-time 300 --max-filesize 536870912 -o "$INPUT_MP4" "$VIDEO_URL"

    FRAMES_DIR="$TMPDIR/frames"
    mkdir -p "$FRAMES_DIR"
    SHOWINFO_LOG="$TMPDIR/showinfo.log"

    # Extract scene-change keyframes scaled to max width 1280px with timestamp logging.
    ffmpeg -y -i "$INPUT_MP4" \
      -vf "select='gt(scene,${SCENE_THRESHOLD})',scale='min(1280,iw)':-2,showinfo" \
      -vsync vfr -q:v 3 "$FRAMES_DIR/scene_%04d.jpg" 2> "$SHOWINFO_LOG" || true

    SCENE_COUNT=$(find "$FRAMES_DIR" -maxdepth 1 -name 'scene_*.jpg' | wc -l | tr -d ' ')
    USE_PREFIX="scene"
    if (( SCENE_COUNT < 3 )); then
      # Fallback to evenly spaced frames when fewer than 3 scene changes fire.
      rm -f "$FRAMES_DIR"/scene_*.jpg
      DURATION=$(ffprobe -v error -show_entries format=duration -of default=noprint_wrappers=1:nokey=1 "$INPUT_MP4" 2>/dev/null || echo "60")
      FALLBACK_COUNT=$(( MAX_KEYFRAMES < 6 ? MAX_KEYFRAMES : 6 ))
      FPS_EXPR=$(python3 -c "d=max(float('${DURATION}' or 60), 1.0); n=max(int('${FALLBACK_COUNT}'), 1); print(f'{n/d:.6f}')")
      ffmpeg -y -i "$INPUT_MP4" \
        -vf "fps=${FPS_EXPR},scale='min(1280,iw)':-2,showinfo" \
        -frames:v "$FALLBACK_COUNT" -q:v 3 "$FRAMES_DIR/even_%04d.jpg" 2> "$SHOWINFO_LOG" || true
      USE_PREFIX="even"
    fi

    # Select up to MAX_KEYFRAMES evenly downsampled frames and extract timestamps.
    SELECTED_JSON="$TMPDIR/selected.json"
    python3 - "$FRAMES_DIR" "$USE_PREFIX" "$SHOWINFO_LOG" "$MAX_KEYFRAMES" "$OUT_PREFIX" "$TASK_ID" "$SELECTED_JSON" << 'PYEOF'
import glob, json, os, re, sys

frames_dir, prefix, log_path, max_kf, out_prefix, task_id, out_json = sys.argv[1:]
max_kf = int(max_kf)
files = sorted(glob.glob(os.path.join(frames_dir, f"{prefix}_*.jpg")))

pts_times = []
if os.path.exists(log_path):
    with open(log_path, "r", errors="ignore") as f:
        for line in f:
            m = re.search(r"pts_time:([0-9]+(?:\.[0-9]+)?)", line)
            if m:
                pts_times.append(float(m.group(1)))

if len(files) > max_kf and max_kf > 0:
    # Evenly downsample to <= max_kf frames preserving first and last.
    if max_kf == 1:
        indices = [0]
    else:
        indices = [round(i * (len(files) - 1) / (max_kf - 1)) for i in range(max_kf)]
        # Deduplicate while preserving order
        seen = set()
        indices = [idx for idx in indices if not (idx in seen or seen.add(idx))]
else:
    indices = list(range(len(files)))

selected = []
for out_idx, src_idx in enumerate(indices, start=1):
    ts = pts_times[src_idx] if src_idx < len(pts_times) else 0.0
    mins = int(ts // 60)
    secs = int(ts % 60)
    gcs_uri = f"{out_prefix.rstrip('/')}/frame_{out_idx:03d}.jpg"
    selected.append({
        "local_path": files[src_idx],
        "gcs_uri": gcs_uri,
        "timestamp_sec": round(ts, 2),
        "label": f"{mins:02d}:{secs:02d}",
    })

with open(out_json, "w") as f:
    json.dump({"status": "ok", "task_id": task_id, "kind": "video_keyframes", "frames": selected}, f)
PYEOF

    # Upload each selected JPEG frame to GCS.
    while IFS=$'\t' read -r local_path gcs_uri; do
      [[ -z "$local_path" ]] && continue
      upload_gcs "$local_path" "$gcs_uri" "image/jpeg"
    done < <(jq -r '.frames[] | [.local_path, .gcs_uri] | @tsv' "$SELECTED_JSON")

    # Emit clean manifest without local_path.
    jq '{status, task_id, kind, frames: [.frames[] | {gcs_uri, timestamp_sec, label}]}' "$SELECTED_JSON" > "$RESULT_FILE"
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

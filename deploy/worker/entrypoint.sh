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
    OUT_PREFIX=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.output_gcs_prefix // empty' | sed 's:/*$::')
    MAX_KEYFRAMES=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.max_keyframes // 12')
    SCENE_THRESHOLD=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.scene_threshold // 0.25')
    if [[ "$VIDEO_URL" != https://* || "$OUT_PREFIX" != gs://* ]]; then
      echo "video_keyframes requires https:// video_url and gs:// output_gcs_prefix" >&2
      exit 2
    fi
    if [[ "$MAX_KEYFRAMES" -lt 1 ]]; then MAX_KEYFRAMES=1; fi
    if [[ "$MAX_KEYFRAMES" -gt 24 ]]; then MAX_KEYFRAMES=24; fi

    curl -fsSL --max-filesize 524288000 --max-time 180 -o "$TMPDIR/input.mp4" "$VIDEO_URL"
    mkdir -p "$TMPDIR/scenes" "$TMPDIR/selected"

    ffmpeg -hide_banner -loglevel info -i "$TMPDIR/input.mp4" \
      -vf "select='gt(scene,${SCENE_THRESHOLD})',scale='min(1280,iw)':-2,showinfo" \
      -vsync vfr -q:v 3 "$TMPDIR/scenes/scene_%04d.jpg" 2> "$TMPDIR/ffmpeg_scene.log" || true

    SCENE_COUNT=$(find "$TMPDIR/scenes" -maxdepth 1 -name 'scene_*.jpg' | wc -l | tr -d ' ')
    if [[ "$SCENE_COUNT" -lt 3 ]]; then
      rm -rf "$TMPDIR/scenes"/*
      DURATION=$(ffprobe -v error -show_entries format=duration -of default=noprint_wrappers=1:nokey=1 "$TMPDIR/input.mp4" 2>/dev/null || echo "60")
      INTERVAL=$(python3 -c "d=max(float('${DURATION}' or 60), 1.0); m=max(int('${MAX_KEYFRAMES}'), 1); print(f'{max(d/m, 1.0):.3f}')")
      ffmpeg -hide_banner -loglevel info -i "$TMPDIR/input.mp4" \
        -vf "fps=1/${INTERVAL},scale='min(1280,iw)':-2,showinfo" \
        -vsync vfr -q:v 3 "$TMPDIR/scenes/scene_%04d.jpg" 2> "$TMPDIR/ffmpeg_scene.log" || true
    fi

    python3 - "$TMPDIR/scenes" "$TMPDIR/selected" "$TMPDIR/ffmpeg_scene.log" "$MAX_KEYFRAMES" "$OUT_PREFIX" "$TASK_ID" "$TMPDIR/manifest_plan.json" << 'PYEOF'
import glob, json, os, re, shutil, sys

scenes_dir, sel_dir, log_path, max_kf_s, out_prefix, task_id, plan_path = sys.argv[1:8]
max_kf = max(1, min(24, int(max_kf_s)))
files = sorted(glob.glob(os.path.join(scenes_dir, "scene_*.jpg")))

pts_times = []
if os.path.exists(log_path):
    with open(log_path, "r", encoding="utf-8", errors="ignore") as f:
        for line in f:
            m = re.search(r"pts_time:([0-9]+(?:\.[0-9]+)?)", line)
            if m:
                pts_times.append(float(m.group(1)))

if len(files) > max_kf:
    step = len(files) / float(max_kf)
    indices = [min(len(files) - 1, int(i * step)) for i in range(max_kf)]
else:
    indices = list(range(len(files)))

frames = []
for out_i, src_i in enumerate(indices, start=1):
    src = files[src_i]
    name = f"frame_{out_i:03d}.jpg"
    dst = os.path.join(sel_dir, name)
    shutil.copy2(src, dst)
    ts = pts_times[src_i] if src_i < len(pts_times) else 0.0
    mins, secs = divmod(int(ts), 60)
    frames.append({
        "local_path": dst,
        "gcs_uri": f"{out_prefix}/{name}",
        "timestamp_sec": round(ts, 2),
        "label": f"{mins:02d}:{secs:02d}",
    })

with open(plan_path, "w", encoding="utf-8") as f:
    json.dump({"status": "ok", "task_id": task_id, "kind": "video_keyframes", "frames": frames}, f)
PYEOF

    jq -r '.frames[] | "\(.local_path)\t\(.gcs_uri)"' "$TMPDIR/manifest_plan.json" | while IFS=$'\t' read -r local_f gcs_f; do
      [[ -n "$local_f" && -f "$local_f" ]] || continue
      upload_gcs "$local_f" "$gcs_f" "image/jpeg"
    done

    jq '{status, task_id, kind, frames: [.frames[] | {gcs_uri, timestamp_sec, label}]}' "$TMPDIR/manifest_plan.json" > "$RESULT_FILE"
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

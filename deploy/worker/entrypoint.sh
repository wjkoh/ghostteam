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

  video_keyframes)
    VIDEO_URL=$(python3 -c 'import json,os; print(str(json.loads(os.environ["TASK_PAYLOAD_JSON"]).get("video_url","")).strip())')
    OUT_PREFIX=$(python3 -c 'import json,os; print(str(json.loads(os.environ["TASK_PAYLOAD_JSON"]).get("output_gcs_prefix","")).strip().rstrip("/"))')
    MAX_KEYFRAMES=$(python3 -c 'import json,os; v=int(json.loads(os.environ["TASK_PAYLOAD_JSON"]).get("max_keyframes",12)); print(max(1,min(24,v)))')
    SCENE_THRESHOLD=$(python3 -c 'import json,os; v=float(json.loads(os.environ["TASK_PAYLOAD_JSON"]).get("scene_threshold",0.25)); print(max(0.05,min(0.95,v)))')
    if [[ "$VIDEO_URL" != https://* ]] || [[ "$OUT_PREFIX" != gs://* ]]; then
      echo "video_keyframes requires https video_url and gs:// output_gcs_prefix" >&2
      exit 2
    fi
    curl -fsSL --max-time 300 --max-filesize 1073741824 -o "$TMPDIR/input.mp4" "$VIDEO_URL"
    mkdir -p "$TMPDIR/frames"
    ffmpeg -hide_banner -loglevel info -i "$TMPDIR/input.mp4" \
      -vf "select='gt(scene,${SCENE_THRESHOLD})',scale='min(1280,iw)':-2,showinfo" \
      -vsync vfr -q:v 3 "$TMPDIR/frames/scene_%04d.jpg" 2>"$TMPDIR/scene.log" || true
    python3 - "$TMPDIR" "$MAX_KEYFRAMES" <<'PYEOF' > "$TMPDIR/selected.json"
import glob, json, os, re, subprocess, sys

tmpdir = sys.argv[1]
max_kf = int(sys.argv[2])
scene_files = sorted(glob.glob(os.path.join(tmpdir, "frames", "scene_*.jpg")))
timestamps = []
if os.path.exists(os.path.join(tmpdir, "scene.log")):
    with open(os.path.join(tmpdir, "scene.log"), "r", errors="replace") as f:
        for line in f:
            m = re.search(r"pts_time:([0-9]+(?:\.[0-9]+)?)", line)
            if m:
                timestamps.append(float(m.group(1)))

entries = []
if len(scene_files) >= 3:
    for idx, path in enumerate(scene_files):
        ts = timestamps[idx] if idx < len(timestamps) else float(idx)
        entries.append((path, ts))
else:
    dur_out = subprocess.check_output(
        ["ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", os.path.join(tmpdir, "input.mp4")],
        text=True,
    ).strip()
    try:
        duration = max(1.0, float(dur_out))
    except ValueError:
        duration = 60.0
    count = min(max_kf, max(3, min(6, int(duration // 15) + 1)))
    fps = count / duration
    subprocess.run(
        ["ffmpeg", "-hide_banner", "-loglevel", "error", "-i", os.path.join(tmpdir, "input.mp4"),
         "-vf", f"fps={fps:.6f},scale='min(1280,iw)':-2", "-q:v", "3", os.path.join(tmpdir, "frames", "even_%04d.jpg")],
        check=True,
    )
    even_files = sorted(glob.glob(os.path.join(tmpdir, "frames", "even_*.jpg")))
    step = duration / max(1, len(even_files))
    for idx, path in enumerate(even_files):
        entries.append((path, round(idx * step, 2)))

if len(entries) > max_kf:
    if max_kf == 1:
        entries = [entries[0]]
    else:
        step = (len(entries) - 1) / float(max_kf - 1)
        entries = [entries[int(round(i * step))] for i in range(max_kf)]

out = []
for idx, (path, ts) in enumerate(entries, start=1):
    sec = max(0, int(round(ts)))
    label = f"{sec // 60:02d}:{sec % 60:02d}"
    out.append({"path": path, "index": idx, "timestamp_sec": round(ts, 2), "label": label})
print(json.dumps(out))
PYEOF
    FRAMES_JSON="[]"
    while IFS=$'\t' read -r fpath fidx fts flabel; do
      [[ -n "$fpath" ]] || continue
      GS_URI="${OUT_PREFIX}/frame_$(printf '%03d' "$fidx").jpg"
      upload_gcs "$fpath" "$GS_URI" "image/jpeg"
      FRAMES_JSON=$(python3 - "$FRAMES_JSON" "$GS_URI" "$fts" "$flabel" <<'PYEOF'
import json, sys
arr = json.loads(sys.argv[1])
arr.append({"gcs_uri": sys.argv[2], "timestamp_sec": float(sys.argv[3]), "label": sys.argv[4]})
print(json.dumps(arr))
PYEOF
)
    done < <(python3 - "$TMPDIR/selected.json" <<'PYEOF'
import json, sys
for item in json.load(open(sys.argv[1])):
    print(f"{item['path']}\t{item['index']}\t{item['timestamp_sec']}\t{item['label']}")
PYEOF
)
    python3 - "$TASK_ID" "$FRAMES_JSON" <<'PYEOF' > "$RESULT_FILE"
import json, sys
print(json.dumps({
    "status": "ok",
    "task_id": sys.argv[1],
    "kind": "video_keyframes",
    "frames": json.loads(sys.argv[2]),
}))
PYEOF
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

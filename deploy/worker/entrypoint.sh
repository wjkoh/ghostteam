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
    VIDEO_URL=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.video_url // empty')
    OUT_PREFIX=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.output_gcs_prefix // empty')
    MAX_KEYFRAMES=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.max_keyframes // 12')
    SCENE_THRESHOLD=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.scene_threshold // 0.25')
    if [[ "$VIDEO_URL" != https://* || "$OUT_PREFIX" != gs://* ]]; then
      echo "video_keyframes requires https:// video_url and gs:// output_gcs_prefix" >&2
      exit 2
    fi
    if ! [[ "$MAX_KEYFRAMES" =~ ^[0-9]+$ ]] || [[ "$MAX_KEYFRAMES" -lt 1 ]]; then
      MAX_KEYFRAMES=12
    elif [[ "$MAX_KEYFRAMES" -gt 24 ]]; then
      MAX_KEYFRAMES=24
    fi
    if ! [[ "$SCENE_THRESHOLD" =~ ^[0-9]+(\.[0-9]+)?$ ]]; then
      SCENE_THRESHOLD="0.25"
    fi
    # Download MP4 to ephemeral $TMPDIR/input.mp4 with strict size (512 MiB) and time (180s) ceilings,
    # rejecting private/loopback/link-local resolved IPs fail-closed.
    python3 - "$VIDEO_URL" "$TMPDIR/input.mp4" << 'PYEOF'
import ipaddress, socket, sys, urllib.parse, urllib.request

url, dst = sys.argv[1], sys.argv[2]
parsed = urllib.parse.urlparse(url)
if parsed.scheme.lower() != "https" or not parsed.hostname:
    raise SystemExit("video_url must be https:// with a valid host")
host = parsed.hostname.lower()
if host == "localhost" or host.endswith((".localhost", ".local", ".internal")):
    raise SystemExit(f"blocked video_url host: {host}")
for info in socket.getaddrinfo(host, parsed.port or 443, type=socket.SOCK_STREAM):
    ip = ipaddress.ip_address(info[4][0])
    if ip.is_private or ip.is_loopback or ip.is_link_local or ip.is_unspecified or ip.is_multicast:
        raise SystemExit(f"blocked video_url IP: {ip}")

max_bytes = 512 * 1024 * 1024
req = urllib.request.Request(url, headers={"User-Agent": "GhostTeam-Worker/1.0"})
total = 0
with urllib.request.urlopen(req, timeout=180) as resp, open(dst, "wb") as out:
    while True:
        chunk = resp.read(1024 * 1024)
        if not chunk:
            break
        total += len(chunk)
        if total > max_bytes:
            raise SystemExit("video_url exceeds 512 MiB safety ceiling")
        out.write(chunk)
PYEOF

    mkdir -p "$TMPDIR/frames" "$TMPDIR/selected"
    ffmpeg -hide_banner -loglevel info -i "$TMPDIR/input.mp4" \
      -vf "select='gt(scene,${SCENE_THRESHOLD})',scale='min(1280,iw)':-2,showinfo" \
      -vsync vfr -q:v 3 "$TMPDIR/frames/scene_%04d.jpg" 2> "$TMPDIR/ffmpeg_scene.log" || true

    SCENE_COUNT=$(find "$TMPDIR/frames" -maxdepth 1 -name 'scene_*.jpg' | wc -l | tr -d ' ')
    if [[ "$SCENE_COUNT" -lt 3 ]]; then
      rm -f "$TMPDIR/frames"/scene_*.jpg
      DURATION=$(ffprobe -v error -show_entries format=duration -of default=noprint_wrappers=1:nokey=1 "$TMPDIR/input.mp4" 2>/dev/null || echo "60")
      python3 - "$TMPDIR/input.mp4" "$TMPDIR/frames" "$DURATION" "$MAX_KEYFRAMES" "$TMPDIR/fallback_ts.json" << 'PYEOF'
import json, math, os, subprocess, sys

src, out_dir, dur_raw, max_kf, ts_file = sys.argv[1], sys.argv[2], sys.argv[3], int(sys.argv[4]), sys.argv[5]
try:
    dur = float(dur_raw)
    if not math.isfinite(dur) or dur <= 0:
        dur = 60.0
except Exception:
    dur = 60.0
count = min(max_kf, 6) if dur >= 30 else min(max_kf, 3)
if count < 1:
    count = 1
timestamps = []
for i in range(count):
    ts = round((i + 0.5) * dur / count, 2)
    out_jpg = os.path.join(out_dir, f"fallback_{i+1:04d}.jpg")
    subprocess.run(
        ["ffmpeg", "-hide_banner", "-loglevel", "error", "-ss", str(ts), "-i", src,
         "-frames:v", "1", "-vf", "scale='min(1280,iw)':-2", "-q:v", "3", out_jpg],
        check=False,
    )
    if os.path.isfile(out_jpg) and os.path.getsize(out_jpg) > 0:
        timestamps.append({"path": out_jpg, "timestamp_sec": ts})
with open(ts_file, "w") as f:
    json.dump(timestamps, f)
PYEOF
    else
      python3 - "$TMPDIR/frames" "$TMPDIR/ffmpeg_scene.log" "$MAX_KEYFRAMES" "$TMPDIR/fallback_ts.json" << 'PYEOF'
import glob, json, os, re, sys

frames_dir, log_path, max_kf, ts_file = sys.argv[1], sys.argv[2], int(sys.argv[3]), sys.argv[4]
files = sorted(glob.glob(os.path.join(frames_dir, "scene_*.jpg")))
pts = []
with open(log_path, "r", errors="replace") as f:
    for line in f:
        m = re.search(r"pts_time:([0-9]+(?:\.[0-9]+)?)", line)
        if m:
            pts.append(round(float(m.group(1)), 2))
items = []
for idx, path in enumerate(files):
    ts = pts[idx] if idx < len(pts) else float(idx)
    items.append({"path": path, "timestamp_sec": ts})
if len(items) > max_kf:
    if max_kf == 1:
        items = [items[0]]
    else:
        step = (len(items) - 1) / float(max_kf - 1)
        items = [items[round(i * step)] for i in range(max_kf)]
with open(ts_file, "w") as f:
    json.dump(items, f)
PYEOF
    fi

    FRAMES_JSON='[]'
    IDX=0
    while IFS=$'\t' read -r FPATH FTS; do
      [[ -z "$FPATH" || ! -f "$FPATH" ]] && continue
      IDX=$((IDX + 1))
      FNAME=$(printf "frame_%03d.jpg" "$IDX")
      DEST_URI="${OUT_PREFIX%/}/${FNAME}"
      upload_gcs "$FPATH" "$DEST_URI" "image/jpeg"
      LABEL=$(printf "frame_%03d" "$IDX")
      FRAMES_JSON=$(echo "$FRAMES_JSON" | jq \
        --arg uri "$DEST_URI" \
        --argjson ts "${FTS:-0}" \
        --arg label "$LABEL" \
        '. + [{gcs_uri: $uri, timestamp_sec: $ts, label: $label}]')
    done < <(jq -r '.[] | [.path, (.timestamp_sec | tostring)] | @tsv' "$TMPDIR/fallback_ts.json")

    jq -n \
      --arg task_id "$TASK_ID" \
      --argjson frames "$FRAMES_JSON" \
      '{status: "ok", task_id: $task_id, kind: "video_keyframes", frames: $frames}' > "$RESULT_FILE"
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

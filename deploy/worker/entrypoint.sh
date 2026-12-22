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
    OUT_PREFIX=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.output_gcs_prefix // empty')
    MAX_FRAMES=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.max_keyframes // 12')
    SCENE_THRESH=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.scene_threshold // 0.25')
    if [[ "$VIDEO_URL" != https://* || "$OUT_PREFIX" != gs://* ]]; then
      echo "video_keyframes requires https:// video_url and gs:// output_gcs_prefix" >&2
      exit 2
    fi
    python3 - "$VIDEO_URL" "$OUT_PREFIX" "$MAX_FRAMES" "$SCENE_THRESH" "$TMPDIR" "$RESULT_FILE" "$TASK_ID" << 'PYEOF'
import ipaddress, json, os, re, socket, subprocess, sys, urllib.parse, urllib.request

video_url, out_prefix, max_frames_raw, thresh_raw, tmpdir, result_file, task_id = sys.argv[1:8]
max_frames = max(1, min(24, int(float(max_frames_raw))))
scene_thresh = max(0.05, min(0.95, float(thresh_raw)))
max_download_bytes = 512 * 1024 * 1024  # 512 MiB ceiling

parsed = urllib.parse.urlparse(video_url)
if parsed.scheme.lower() != "https" or not parsed.hostname:
    raise SystemExit("video_keyframes: invalid https video_url")
host = parsed.hostname.lower()
if host in ("localhost",) or host.endswith((".localhost", ".local", ".internal")):
    raise SystemExit(f"video_keyframes: disallowed host {host}")
for info in socket.getaddrinfo(host, parsed.port or 443, type=socket.SOCK_STREAM):
    ip = ipaddress.ip_address(info[4][0])
    if ip.is_private or ip.is_loopback or ip.is_link_local or ip.is_multicast or ip.is_unspecified:
        raise SystemExit(f"video_keyframes: disallowed resolved IP {ip}")

mp4_path = os.path.join(tmpdir, "input.mp4")
req = urllib.request.Request(video_url, headers={"User-Agent": "ghostteam-worker/1.0"})
total = 0
with urllib.request.urlopen(req, timeout=180) as resp, open(mp4_path, "wb") as out:
    while True:
        chunk = resp.read(1 << 20)
        if not chunk:
            break
        total += len(chunk)
        if total > max_download_bytes:
            raise SystemExit("video_keyframes: mp4 exceeds 512 MiB ceiling")
        out.write(chunk)

frames_dir = os.path.join(tmpdir, "frames")
os.makedirs(frames_dir, exist_ok=True)
vf = f"select='gt(scene,{scene_thresh})',scale='min(1280,iw)':-2,showinfo"
proc = subprocess.run(
    ["ffmpeg", "-hide_banner", "-i", mp4_path, "-vf", vf, "-vsync", "vfr", "-q:v", "4", os.path.join(frames_dir, "scene_%04d.jpg")],
    capture_output=True, text=True, timeout=300
)
pts_list = [float(m.group(1)) for m in re.finditer(r"pts_time:([0-9.]+)", proc.stderr or "")]
files = sorted(f for f in os.listdir(frames_dir) if f.startswith("scene_") and f.endswith(".jpg"))
extracted = [(os.path.join(frames_dir, f), pts_list[i] if i < len(pts_list) else 0.0, "scene_change") for i, f in enumerate(files)]

if len(extracted) < 3:
    dur = 60.0
    probe = subprocess.run(
        ["ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", mp4_path],
        capture_output=True, text=True, timeout=30
    )
    try:
        d = float((probe.stdout or "").strip())
        if d > 0:
            dur = d
    except ValueError:
        pass
    target = min(max_frames, max(3, min(6, int(dur // 30) + 1)))
    interval = max(1.0, dur / (target + 1))
    fallback_dir = os.path.join(tmpdir, "fallback")
    os.makedirs(fallback_dir, exist_ok=True)
    extracted = []
    for idx in range(target):
        ts = round(interval * (idx + 1), 2)
        out_jpg = os.path.join(fallback_dir, f"even_{idx+1:04d}.jpg")
        subprocess.run(
            ["ffmpeg", "-hide_banner", "-loglevel", "error", "-ss", str(ts), "-i", mp4_path,
             "-frames:v", "1", "-vf", "scale='min(1280,iw)':-2", "-q:v", "4", out_jpg],
            timeout=60, check=False
        )
        if os.path.exists(out_jpg) and os.path.getsize(out_jpg) > 0:
            extracted.append((out_jpg, ts, "evenly_spaced"))

if len(extracted) > max_frames:
    step = len(extracted) / float(max_frames)
    extracted = [extracted[int(i * step)] for i in range(max_frames)]

tok_req = urllib.request.Request(
    "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token",
    headers={"Metadata-Flavor": "Google"},
)
with urllib.request.urlopen(tok_req, timeout=5) as r:
    tok = json.loads(r.read().decode())["access_token"]

rest = out_prefix[len("gs://"):].rstrip("/")
bucket, prefix = rest.split("/", 1) if "/" in rest else (rest, "")
manifest_frames = []
for idx, (path, ts, label) in enumerate(extracted, start=1):
    name = f"frame_{idx:03d}.jpg"
    obj = f"{prefix}/{name}" if prefix else name
    with open(path, "rb") as f:
        data = f.read()
    up_url = f"https://storage.googleapis.com/upload/storage/v1/b/{urllib.parse.quote(bucket, safe='')}/o?uploadType=media&name={urllib.parse.quote(obj, safe='')}"
    up_req = urllib.request.Request(up_url, data=data, method="POST", headers={"Authorization": f"Bearer {tok}", "Content-Type": "image/jpeg"})
    with urllib.request.urlopen(up_req, timeout=120) as r:
        if r.status < 200 or r.status >= 300:
            raise RuntimeError(f"gcs upload failed: {r.status}")
    manifest_frames.append({"gcs_uri": f"gs://{bucket}/{obj}", "timestamp_sec": round(ts, 2), "label": label})

with open(result_file, "w") as out:
    json.dump({"status": "ok", "task_id": task_id, "kind": "video_keyframes", "frames": manifest_frames}, out)
PYEOF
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

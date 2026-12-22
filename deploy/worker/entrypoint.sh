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
    MAX_KF=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.max_keyframes // 12')
    SCENE_THRESH=$(echo "$TASK_PAYLOAD_JSON" | jq -r '.scene_threshold // 0.25')
    if [[ "$VIDEO_URL" != https://* || "$OUT_PREFIX" != gs://* ]]; then
      echo "video_keyframes requires https:// video_url and gs:// output_gcs_prefix" >&2
      exit 2
    fi
    if [[ "$MAX_KF" -lt 1 ]]; then MAX_KF=12; fi
    if [[ "$MAX_KF" -gt 24 ]]; then MAX_KF=24; fi

    # Download MP4 to ephemeral $TMPDIR with strict size (1.5 GiB) and timeout (300s) ceilings.
    python3 - "$VIDEO_URL" "$TMPDIR/input.mp4" << 'PYEOF'
import ipaddress, socket, sys, urllib.parse, urllib.request
raw_url, dst = sys.argv[1:3]
u = urllib.parse.urlparse(raw_url)
if u.scheme.lower() != "https" or not u.hostname:
    raise RuntimeError("video_url must be https://")
host = u.hostname.lower()
if host in ("localhost",) or host.endswith((".localhost", ".local", ".internal")):
    raise RuntimeError(f"blocked host: {host}")
for info in socket.getaddrinfo(host, u.port or 443, type=socket.SOCK_STREAM):
    ip = ipaddress.ip_address(info[4][0])
    if ip.is_private or ip.is_loopback or ip.is_link_local or ip.is_multicast or ip.is_unspecified:
        raise RuntimeError(f"blocked resolved IP: {ip}")
max_bytes = 1536 * 1024 * 1024
req = urllib.request.Request(raw_url, headers={"User-Agent": "ghostteam-worker/1.0"})
written = 0
with urllib.request.urlopen(req, timeout=300) as r, open(dst, "wb") as out:
    while True:
        chunk = r.read(1 << 20)
        if not chunk:
            break
        written += len(chunk)
        if written > max_bytes:
            raise RuntimeError(f"video download exceeds {max_bytes} byte cap")
        out.write(chunk)
PYEOF

    mkdir -p "$TMPDIR/frames_raw" "$TMPDIR/frames_sel"
    # Extract scene-change keyframes scaled to max width 1280px and capture timestamps via showinfo.
    ffmpeg -hide_banner -loglevel info -i "$TMPDIR/input.mp4" \
      -vf "select='gt(scene,${SCENE_THRESH})',scale='min(1280,iw)':-2,showinfo" \
      -vsync vfr -q:v 4 "$TMPDIR/frames_raw/scene_%04d.jpg" 2> "$TMPDIR/showinfo.log" || true

    # Parse extracted scene frames and fall back to evenly spaced frames if < 3 scene changes fired,
    # or downsample evenly if > MAX_KF frames fired.
    python3 - "$TMPDIR/input.mp4" "$TMPDIR/frames_raw" "$TMPDIR/frames_sel" "$TMPDIR/showinfo.log" "$MAX_KF" "$TMPDIR/manifest_local.json" << 'PYEOF'
import glob, json, os, re, shutil, subprocess, sys
input_mp4, raw_dir, sel_dir, showinfo_log, max_kf_s, manifest_out = sys.argv[1:7]
max_kf = max(1, min(24, int(max_kf_s)))

pts_list = []
if os.path.exists(showinfo_log):
    with open(showinfo_log, "r", errors="replace") as f:
        for line in f:
            m = re.search(r"pts_time:([0-9]+(?:\.[0-9]+)?)", line)
            if m:
                pts_list.append(round(float(m.group(1)), 2))

raw_files = sorted(glob.glob(os.path.join(raw_dir, "scene_*.jpg")))
candidates = []
for idx, path in enumerate(raw_files):
    ts = pts_list[idx] if idx < len(pts_list) else float(idx)
    candidates.append((path, ts, "scene_change"))

if len(candidates) < 3:
    # Fallback: evenly spaced frames across the video duration.
    dur = 0.0
    try:
        out = subprocess.check_output(
            ["ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", input_mp4],
            text=True, timeout=30,
        ).strip()
        dur = float(out)
    except Exception:
        dur = 0.0
    if dur > 1.0:
        n = min(max_kf, 6)
        candidates = []
        for i in range(n):
            ts = round((dur * (i + 0.5)) / n, 2)
            out_jpg = os.path.join(raw_dir, f"even_{i+1:04d}.jpg")
            subprocess.run(
                ["ffmpeg", "-hide_banner", "-loglevel", "error", "-ss", str(ts), "-i", input_mp4,
                 "-vf", "scale='min(1280,iw)':-2", "-frames:v", "1", "-q:v", "4", out_jpg],
                check=False, timeout=30,
            )
            if os.path.exists(out_jpg) and os.path.getsize(out_jpg) > 0:
                candidates.append((out_jpg, ts, "evenly_spaced"))

# Downsample evenly if more than max_kf frames fired.
if len(candidates) > max_kf:
    step = len(candidates) / float(max_kf)
    selected = [candidates[int(i * step)] for i in range(max_kf)]
else:
    selected = candidates

manifest = []
for i, (src, ts, label) in enumerate(selected, start=1):
    name = f"frame_{i:03d}.jpg"
    dst = os.path.join(sel_dir, name)
    shutil.copyfile(src, dst)
    manifest.append({"file": name, "timestamp_sec": ts, "label": label})

with open(manifest_out, "w") as f:
    json.dump(manifest, f)
PYEOF

    FRAMES_JSON="[]"
    while IFS=$'\t' read -r fname ts label; do
      [[ -z "$fname" ]] && continue
      dst="${OUT_PREFIX%/}/${fname}"
      upload_gcs "$TMPDIR/frames_sel/${fname}" "$dst" "image/jpeg"
      FRAMES_JSON=$(echo "$FRAMES_JSON" | jq \
        --arg u "$dst" --argjson t "$ts" --arg l "$label" \
        '. + [{gcs_uri:$u, timestamp_sec:$t, label:$l}]')
    done < <(jq -r '.[] | [.file, (.timestamp_sec|tostring), .label] | @tsv' "$TMPDIR/manifest_local.json")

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

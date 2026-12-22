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
    if [[ -z "$VIDEO_URL" || -z "$OUT_PREFIX" ]]; then
      echo "video_keyframes requires video_url and output_gcs_prefix" >&2
      exit 2
    fi
    if [[ "$OUT_PREFIX" != gs://*/* ]]; then
      echo "video_keyframes requires valid gs:// output_gcs_prefix" >&2
      exit 2
    fi
    if ! [[ "$MAX_KEYFRAMES" =~ ^[0-9]+$ ]] || (( MAX_KEYFRAMES < 1 )); then
      MAX_KEYFRAMES=12
    fi
    if (( MAX_KEYFRAMES > 24 )); then
      MAX_KEYFRAMES=24
    fi

    # Fail-closed SSRF-safe HTTPS download with manual redirect re-validation and strict size/time caps.
    python3 - "$VIDEO_URL" "$TMPDIR/input.mp4" << 'PYEOF'
import ipaddress
import socket
import sys
import urllib.error
import urllib.parse
import urllib.request

MAX_REDIRECTS = 5
MAX_BYTES = 512 * 1024 * 1024  # 512 MiB ceiling
TIMEOUT_SEC = 120
CGNAT_NET = ipaddress.ip_network("100.64.0.0/10")

class NoRedirectHandler(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None

def is_public_ip(ip_str: str) -> bool:
    ip = ipaddress.ip_address(ip_str)
    if isinstance(ip, ipaddress.IPv6Address) and ip.ipv4_mapped is not None:
        ip = ip.ipv4_mapped
    if isinstance(ip, ipaddress.IPv4Address) and ip in CGNAT_NET:
        return False
    return (
        ip.is_global
        and not ip.is_private
        and not ip.is_loopback
        and not ip.is_link_local
        and not ip.is_multicast
        and not ip.is_unspecified
        and not ip.is_reserved
    )

def validate_url(raw_url: str) -> str:
    parsed = urllib.parse.urlsplit(raw_url.strip())
    if parsed.scheme.lower() != "https":
        raise ValueError(f"blocked non-https scheme: {parsed.scheme!r}")
    if parsed.username is not None or parsed.password is not None:
        raise ValueError("blocked userinfo in URL")
    host = (parsed.hostname or "").rstrip(".").lower()
    if not host:
        raise ValueError("missing hostname")
    if (
        host == "localhost"
        or host.endswith(".localhost")
        or host == "metadata"
        or host == "metadata.google.internal"
        or host.endswith(".internal")
        or host.endswith(".local")
    ):
        raise ValueError(f"blocked hostname: {host!r}")
    port = parsed.port or 443
    infos = socket.getaddrinfo(host, port, type=socket.SOCK_STREAM)
    if not infos:
        raise ValueError(f"DNS resolution returned no addresses for {host!r}")
    for _, _, _, _, sockaddr in infos:
        addr = sockaddr[0]
        if not is_public_ip(addr):
            raise ValueError(f"blocked non-public resolved IP {addr!r} for {host!r}")
    return raw_url

opener = urllib.request.build_opener(NoRedirectHandler())
current_url = sys.argv[1]
out_path = sys.argv[2]

for hop in range(MAX_REDIRECTS + 1):
    validate_url(current_url)
    req = urllib.request.Request(current_url, method="GET")
    try:
        resp = opener.open(req, timeout=TIMEOUT_SEC)
    except urllib.error.HTTPError as exc:
        if exc.code in (301, 302, 303, 307, 308):
            location = exc.headers.get("Location")
            exc.close()
            if not location or hop >= MAX_REDIRECTS:
                raise SystemExit(f"redirect error or too many redirects at hop {hop}")
            current_url = urllib.parse.urljoin(current_url, location)
            continue
        raise
    with resp, open(out_path, "wb") as out_f:
        total = 0
        while True:
            chunk = resp.read(1024 * 1024)
            if not chunk:
                break
            total += len(chunk)
            if total > MAX_BYTES:
                raise SystemExit(f"video exceeds {MAX_BYTES} byte ceiling")
            out_f.write(chunk)
    break
PYEOF

    FRAMES_DIR="$TMPDIR/frames"
    mkdir -p "$FRAMES_DIR"
    ffmpeg -hide_banner -loglevel info -y -i "$TMPDIR/input.mp4" \
      -vf "select='gt(scene,${SCENE_THRESHOLD})',scale='min(1280,iw)':-2,showinfo" \
      -vsync vfr -q:v 3 "$FRAMES_DIR/scene_%04d.jpg" 2>"$TMPDIR/scene.log" || true

    SCENE_COUNT=$(find "$FRAMES_DIR" -maxdepth 1 -name 'scene_*.jpg' | wc -l | tr -d ' ')
    USE_PREFIX="scene"
    if (( SCENE_COUNT < 3 )); then
      rm -f "$FRAMES_DIR"/scene_*.jpg
      DURATION=$(ffprobe -v error -show_entries format=duration -of default=noprint_wrappers=1:nokey=1 "$TMPDIR/input.mp4" 2>/dev/null || echo "60")
      FALLBACK_TARGET=$(( MAX_KEYFRAMES < 6 ? MAX_KEYFRAMES : 6 ))
      INTERVAL=$(python3 -c "d=max(1.0, float('${DURATION:-60}')); n=max(1, int('${FALLBACK_TARGET}')); print(f'{d/(n+1):.3f}')")
      ffmpeg -hide_banner -loglevel info -y -i "$TMPDIR/input.mp4" \
        -vf "fps=1/${INTERVAL},scale='min(1280,iw)':-2,showinfo" \
        -vsync vfr -q:v 3 "$FRAMES_DIR/even_%04d.jpg" 2>"$TMPDIR/scene.log" || true
      USE_PREFIX="even"
    fi

    SELECTED_JSON="$TMPDIR/selected.json"
    python3 - "$FRAMES_DIR" "$USE_PREFIX" "$TMPDIR/scene.log" "$MAX_KEYFRAMES" "$SELECTED_JSON" << 'PYEOF'
import glob
import json
import os
import re
import sys

frames_dir, prefix, log_path, max_k, out_json = sys.argv[1], sys.argv[2], sys.argv[3], int(sys.argv[4]), sys.argv[5]
files = sorted(glob.glob(os.path.join(frames_dir, f"{prefix}_*.jpg")))
timestamps = []
if os.path.exists(log_path):
    with open(log_path, "r", encoding="utf-8", errors="replace") as f:
        for line in f:
            m = re.search(r"pts_time:([0-9]+(?:\.[0-9]+)?)", line)
            if m:
                timestamps.append(float(m.group(1)))

entries = []
for idx, path in enumerate(files):
    ts = timestamps[idx] if idx < len(timestamps) else float(idx)
    entries.append({"path": path, "timestamp_sec": round(ts, 2)})

if len(entries) > max_k:
    step = len(entries) / float(max_k)
    entries = [entries[min(len(entries) - 1, int(i * step))] for i in range(max_k)]

with open(out_json, "w", encoding="utf-8") as f:
    json.dump(entries, f)
PYEOF

    FRAMES_MANIFEST="[]"
    IDX=0
    while IFS= read -r row; do
      IDX=$((IDX + 1))
      FPATH=$(echo "$row" | jq -r '.path')
      TS_SEC=$(echo "$row" | jq -r '.timestamp_sec')
      FNAME=$(printf "frame_%04d.jpg" "$IDX")
      GS_URI="${OUT_PREFIX%/}/${FNAME}"
      upload_gcs "$FPATH" "$GS_URI" "image/jpeg"
      LABEL=$(python3 -c "s=int(float('${TS_SEC}')); print(f'{s//60:02d}:{s%60:02d}')")
      FRAMES_MANIFEST=$(echo "$FRAMES_MANIFEST" | jq \
        --arg uri "$GS_URI" \
        --argjson ts "$TS_SEC" \
        --arg lbl "$LABEL" \
        '. + [{gcs_uri: $uri, timestamp_sec: $ts, label: $lbl}]')
    done < <(jq -c '.[]' "$SELECTED_JSON")

    jq -n \
      --arg tid "$TASK_ID" \
      --argjson frames "$FRAMES_MANIFEST" \
      '{status: "ok", task_id: $tid, kind: "video_keyframes", frames: $frames}' > "$RESULT_FILE"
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

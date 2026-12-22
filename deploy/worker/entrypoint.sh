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
    video_url=$(python3 -c 'import json,os; print(json.loads(os.environ["TASK_PAYLOAD_JSON"]).get("video_url",""))')
    out_gcs_prefix=$(python3 -c 'import json,os; print(json.loads(os.environ["TASK_PAYLOAD_JSON"]).get("output_gcs_prefix",""))')
    max_keyframes=$(python3 -c 'import json,os; v=int(json.loads(os.environ["TASK_PAYLOAD_JSON"]).get("max_keyframes",12) or 12); print(max(1,min(24,v)))')
    scene_threshold=$(python3 -c 'import json,os; v=float(json.loads(os.environ["TASK_PAYLOAD_JSON"]).get("scene_threshold",0.25) or 0.25); print(max(0.05,min(0.95,v)))')
    if [[ -z "$video_url" ]]; then
      echo "video_keyframes requires video_url" >&2
      exit 2
    fi
    if [[ -z "$out_gcs_prefix" ]]; then
      echo "video_keyframes requires output_gcs_prefix" >&2
      exit 2
    fi

    input_video="$TMPDIR/input.mp4"
    python3 - "$video_url" "$input_video" <<'PY'
import ipaddress, socket, sys, urllib.error, urllib.parse, urllib.request

MAX_VIDEO_BYTES = 512 * 1024 * 1024
MAX_REDIRECTS = 5
CGNAT = ipaddress.ip_network("100.64.0.0/10")

def validate_media_url(raw_url: str) -> str:
    u = urllib.parse.urlparse(raw_url.strip())
    if u.scheme.lower() != "https":
        raise ValueError(f"blocked non-https scheme: {u.scheme!r}")
    if u.username is not None or u.password is not None:
        raise ValueError("blocked userinfo in media URL")
    host = (u.hostname or "").strip().lower().rstrip(".")
    if not host:
        raise ValueError("missing host in media URL")
    if host in ("localhost", "metadata", "metadata.google.internal") or host.endswith((".localhost", ".local", ".internal", ".arpa")):
        raise ValueError(f"blocked media host: {host!r}")
    port = u.port or 443
    try:
        infos = socket.getaddrinfo(host, port, type=socket.SOCK_STREAM)
    except OSError as exc:
        raise ValueError(f"DNS resolution failed for {host!r}: {exc}") from exc
    if not infos:
        raise ValueError(f"no DNS results for {host!r}")
    for _, _, _, _, sockaddr in infos:
        ip = ipaddress.ip_address(sockaddr[0])
        if isinstance(ip, ipaddress.IPv6Address) and ip.ipv4_mapped is not None:
            ip = ip.ipv4_mapped
        if (not ip.is_global) or ip.is_private or ip.is_loopback or ip.is_link_local or ip.is_multicast or ip.is_reserved or ip.is_unspecified:
            raise ValueError(f"blocked non-global IP {ip} for {host!r}")
        if isinstance(ip, ipaddress.IPv4Address) and ip in CGNAT:
            raise ValueError(f"blocked CGNAT IP {ip} for {host!r}")
    return raw_url.strip()

class SafeRedirectHandler(urllib.request.HTTPRedirectHandler):
    def __init__(self):
        super().__init__()
        self._hops = 0

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        self._hops += 1
        if self._hops > MAX_REDIRECTS:
            raise urllib.error.HTTPError(req.full_url, code, "too many redirects", headers, fp)
        target = urllib.parse.urljoin(req.full_url, newurl)
        validate_media_url(target)
        return super().redirect_request(req, fp, code, msg, headers, target)

url, dst = sys.argv[1], sys.argv[2]
validate_media_url(url)
opener = urllib.request.build_opener(SafeRedirectHandler())
req = urllib.request.Request(url, headers={"User-Agent": "ghostteam-worker/1.0"})
total = 0
with opener.open(req, timeout=120) as resp, open(dst, "wb") as out:
    while True:
        chunk = resp.read(65536)
        if not chunk:
            break
        total += len(chunk)
        if total > MAX_VIDEO_BYTES:
            raise ValueError(f"video exceeds {MAX_VIDEO_BYTES} byte cap")
        out.write(chunk)
PY

    mkdir -p "$TMPDIR/scene_frames" "$TMPDIR/selected_frames"
    scene_log="$TMPDIR/ffmpeg_scene.log"
    ffmpeg -hide_banner -loglevel info -y -i "$input_video" \
      -vf "select='gt(scene,${scene_threshold})',scale='min(1280,iw)':-2,showinfo" \
      -vsync vfr -q:v 3 "$TMPDIR/scene_frames/frame_%04d.jpg" 2>"$scene_log" || true

    manifest_json=$(python3 - "$input_video" "$TMPDIR/scene_frames" "$TMPDIR/selected_frames" "$scene_log" "$max_keyframes" <<'PY'
import glob, json, os, re, shutil, subprocess, sys

video_path, scene_dir, selected_dir, log_path, max_kf = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4], int(sys.argv[5])

def probe_duration(path: str) -> float:
    try:
        out = subprocess.check_output(
            ["ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", path],
            text=True, timeout=30
        ).strip()
        val = float(out)
        return val if val > 0 else 0.0
    except Exception:
        return 0.0

def extract_frame_at(video_path: str, ts: float, out_jpg: str) -> bool:
    cmd = [
        "ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
        "-ss", f"{ts:.2f}", "-i", video_path,
        "-frames:v", "1", "-vf", "scale='min(1280,iw)':-2", "-q:v", "3", out_jpg
    ]
    subprocess.run(cmd, check=False, timeout=30)
    return os.path.exists(out_jpg) and os.path.getsize(out_jpg) > 0

scene_files = sorted(glob.glob(os.path.join(scene_dir, "frame_*.jpg")))
pts_times = []
if os.path.exists(log_path):
    with open(log_path, "r", encoding="utf-8", errors="ignore") as f:
        for line in f:
            m = re.search(r"pts_time:([0-9]+(?:\.[0-9]+)?)", line)
            if m:
                pts_times.append(float(m.group(1)))

raw_candidates = []
for idx, fpath in enumerate(scene_files):
    if not (os.path.exists(fpath) and os.path.getsize(fpath) > 0):
        continue
    ts = pts_times[idx] if idx < len(pts_times) else 0.0
    raw_candidates.append((fpath, round(ts, 2)))

# Collapse rapid <1.5s scene-change bursts (e.g. black transition frames right next to
# a newly shared screen), keeping the highest-entropy (largest JPEG) frame per burst.
candidates = []
for fpath, ts in raw_candidates:
    if candidates and abs(ts - candidates[-1][1]) < 1.5:
        if os.path.getsize(fpath) >= os.path.getsize(candidates[-1][0]):
            candidates[-1] = (fpath, ts)
    else:
        candidates.append((fpath, ts))

# Hybrid gap-fill: preserve sharp scene-change transitions, then fill unused keyframe slots
# across the longest time gaps so camera-only stretches (handheld objects, whiteboards,
# shared-room speaker changes) are never left with long blind intervals.
dur = probe_duration(video_path)
if dur > 0 and len(candidates) < max_kf:
    min_gap_sec = 4.0
    target = min(max_kf, max(1, int(dur // min_gap_sec)))
    gap_idx = 0
    while len(candidates) < target:
        candidates.sort(key=lambda item: item[1])
        boundaries = [0.0] + [ts for _, ts in candidates] + [dur]
        best_gap = 0.0
        best_mid = -1.0
        for i in range(len(boundaries) - 1):
            left, right = boundaries[i], boundaries[i + 1]
            gap = right - left
            if gap > best_gap:
                best_gap = gap
                best_mid = round((left + right) / 2.0, 2)
        if best_gap < min_gap_sec or best_mid <= 0.0 or best_mid >= dur:
            break
        gap_idx += 1
        out_jpg = os.path.join(scene_dir, f"gap_{gap_idx:04d}.jpg")
        if extract_frame_at(video_path, best_mid, out_jpg):
            candidates.append((out_jpg, best_mid))
        else:
            break
    candidates.sort(key=lambda item: item[1])
elif len(candidates) == 0:
    fallback_jpg = os.path.join(scene_dir, "even_0001.jpg")
    if extract_frame_at(video_path, 0.0, fallback_jpg):
        candidates.append((fallback_jpg, 0.0))

if len(candidates) > max_kf:
    if max_kf == 1:
        candidates = [candidates[0]]
    else:
        step = (len(candidates) - 1) / float(max_kf - 1)
        candidates = [candidates[round(i * step)] for i in range(max_kf)]

selected = []
for idx, (src_path, ts) in enumerate(candidates, start=1):
    dst_name = f"frame_{idx:03d}.jpg"
    dst_path = os.path.join(selected_dir, dst_name)
    shutil.copy2(src_path, dst_path)
    mins = int(ts) // 60
    secs = int(ts) % 60
    selected.append({
        "file": dst_path,
        "name": dst_name,
        "timestamp_sec": ts,
        "label": f"{mins:02d}:{secs:02d}",
    })

print(json.dumps(selected))
PY
)

    manifest_tsv=$(python3 - "$manifest_json" <<'PY'
import json, sys
for item in json.loads(sys.argv[1]):
    print(f"{item['file']}\t{item['name']}\t{item['timestamp_sec']}\t{item['label']}")
PY
)

    uploaded_frames="[]"
    while IFS=$'\t' read -r fpath fname ts label; do
      [[ -z "$fpath" ]] && continue
      dest_uri="${out_gcs_prefix%/}/${fname}"
      upload_gcs "$fpath" "$dest_uri" "image/jpeg"
      uploaded_frames=$(python3 - "$uploaded_frames" "$dest_uri" "$ts" "$label" <<'PY'
import json, sys
arr = json.loads(sys.argv[1])
arr.append({"gcs_uri": sys.argv[2], "timestamp_sec": float(sys.argv[3]), "label": sys.argv[4]})
print(json.dumps(arr))
PY
)
    done <<< "$manifest_tsv"

    python3 - "$TASK_ID" "$out_gcs_prefix" "$uploaded_frames" <<'PY' >"$RESULT_FILE"
import json, sys
task_id, prefix, frames = sys.argv[1], sys.argv[2], json.loads(sys.argv[3])
print(json.dumps({
    "status": "ok",
    "task_id": task_id,
    "kind": "video_keyframes",
    "output_gcs_prefix": prefix,
    "frame_count": len(frames),
    "frames": frames,
}))
PY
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

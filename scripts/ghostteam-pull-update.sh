#!/usr/bin/env bash
# Self-healing pull updater for GhostTeam Linux deployments.
# Polls a GitHub rolling release (default: main-latest), verifies SHA-256,
# backs up the working binary to .prev, performs a graceful systemd restart,
# checks /readyz, and automatically rolls back + tombstones bad SHAs on failure.

set -euo pipefail

REPO="${GHOSTTEAM_RELEASE_REPO:-wjkoh/ghostteam}"
TAG="${GHOSTTEAM_RELEASE_TAG:-main-latest}"
TOKEN="${GHOSTTEAM_RELEASE_TOKEN:-${GITHUB_TOKEN:-${BUILDER_GITHUB_TOKEN:-}}}"
BIN_PATH="${GHOSTTEAM_BIN_PATH:-/usr/local/bin/ghostteam}"
PREV_PATH="${BIN_PATH}.prev"
SERVICE="${GHOSTTEAM_SERVICE:-ghostteam.service}"
READY_URL="${GHOSTTEAM_READY_URL:-http://127.0.0.1:8090/readyz}"
STATE_DIR="${GHOSTTEAM_UPDATE_STATE_DIR:-/var/lib/ghostteam/updater}"
LOCK_FILE="${STATE_DIR}/update.lock"
CURRENT_SHA_FILE="${STATE_DIR}/current.sha"
BAD_SHA_FILE="${STATE_DIR}/bad.sha"

mkdir -p "${STATE_DIR}"
exec 9>"${LOCK_FILE}"
if ! flock -n 9; then
  exit 0
fi

TMP_DIR="$(mktemp -d /tmp/ghostteam-pull.XXXXXX)"
cleanup() { rm -rf "${TMP_DIR}"; }
trap cleanup EXIT

RELEASE_JSON="${TMP_DIR}/release.json"
if [[ -n "${TOKEN}" ]]; then
  if ! curl -fsSL --max-time 20 \
    -H "Authorization: Bearer ${TOKEN}" \
    -H "Accept: application/vnd.github+json" \
    -H "X-GitHub-Api-Version: 2022-11-28" \
    "https://api.github.com/repos/${REPO}/releases/tags/${TAG}" \
    -o "${RELEASE_JSON}"; then
    echo "ghostteam-pull-update: release ${TAG} not available yet via GitHub API for ${REPO}" >&2
    exit 0
  fi
fi

download_asset() {
  local name="$1"
  local dest="$2"
  local timeout="${3:-20}"
  if [[ -n "${TOKEN}" ]]; then
    local asset_url
    asset_url="$(python3 -c '
import json, sys
rel = json.load(open(sys.argv[1]))
target = sys.argv[2]
for a in rel.get("assets", []):
    if a.get("name") == target:
        print(a.get("url", ""))
        break
' "${RELEASE_JSON}" "${name}")"
    if [[ -z "${asset_url}" ]]; then
      echo "ghostteam-pull-update: asset ${name} missing from release ${TAG}" >&2
      return 1
    fi
    curl -fsSL --max-time "${timeout}" \
      -H "Authorization: Bearer ${TOKEN}" \
      -H "Accept: application/octet-stream" \
      -H "X-GitHub-Api-Version: 2022-11-28" \
      "${asset_url}" -o "${dest}"
  else
    curl -fsSL --max-time "${timeout}" \
      "https://github.com/${REPO}/releases/download/${TAG}/${name}" \
      -o "${dest}"
  fi
}

if ! download_asset "release-meta.json" "${TMP_DIR}/release-meta.json" 20; then
  echo "ghostteam-pull-update: release-meta.json not available yet for ${REPO}@${TAG}" >&2
  exit 0
fi

REMOTE_SHA="$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d.get("sha","").strip())' "${TMP_DIR}/release-meta.json")"
if [[ -z "${REMOTE_SHA}" ]]; then
  echo "ghostteam-pull-update: empty sha in release-meta.json" >&2
  exit 1
fi

CURRENT_SHA=""
if [[ -f "${CURRENT_SHA_FILE}" ]]; then
  CURRENT_SHA="$(tr -d '[:space:]' < "${CURRENT_SHA_FILE}")"
fi
if [[ "${REMOTE_SHA}" == "${CURRENT_SHA}" ]]; then
  exit 0
fi

if [[ -f "${BAD_SHA_FILE}" ]]; then
  BAD_SHA="$(tr -d '[:space:]' < "${BAD_SHA_FILE}")"
  if [[ "${REMOTE_SHA}" == "${BAD_SHA}" ]]; then
    echo "ghostteam-pull-update: skipping known-bad sha ${REMOTE_SHA:0:7}" >&2
    exit 0
  fi
fi

echo "ghostteam-pull-update: pulling ${REPO}@${REMOTE_SHA:0:7} from tag ${TAG}"
download_asset "ghostteam-linux-amd64" "${TMP_DIR}/ghostteam-linux-amd64" 60
download_asset "ghostteam-linux-amd64.sha256" "${TMP_DIR}/ghostteam-linux-amd64.sha256" 20

(cd "${TMP_DIR}" && sha256sum -c ghostteam-linux-amd64.sha256)

if [[ -x "${BIN_PATH}" ]]; then
  cp -f "${BIN_PATH}" "${PREV_PATH}"
fi
install -m 0755 "${TMP_DIR}/ghostteam-linux-amd64" "${BIN_PATH}"

wait_ready() {
  for _ in $(seq 1 20); do
    if systemctl is-active --quiet "${SERVICE}" && [[ "$(curl -fsS --max-time 2 "${READY_URL}" 2>/dev/null || true)" == "ready" ]]; then
      return 0
    fi
    sleep 1
  done
  return 1
}

if systemctl restart "${SERVICE}" && wait_ready; then
  printf '%s\n' "${REMOTE_SHA}" > "${CURRENT_SHA_FILE}"
  rm -f "${BAD_SHA_FILE}"
  echo "ghostteam-pull-update: updated cleanly to ${REMOTE_SHA:0:7} (/readyz = ready)"
  exit 0
fi

echo "ghostteam-pull-update: ERROR new build ${REMOTE_SHA:0:7} failed /readyz; rolling back to ${PREV_PATH}" >&2
printf '%s\n' "${REMOTE_SHA}" > "${BAD_SHA_FILE}"
if [[ -x "${PREV_PATH}" ]]; then
  install -m 0755 "${PREV_PATH}" "${BIN_PATH}"
  systemctl restart "${SERVICE}" || true
  if wait_ready; then
    echo "ghostteam-pull-update: rollback to ${PREV_PATH} succeeded (/readyz = ready)" >&2
  else
    echo "ghostteam-pull-update: CRITICAL rollback also failed /readyz" >&2
  fi
fi
exit 1

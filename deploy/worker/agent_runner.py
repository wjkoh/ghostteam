#!/usr/bin/env python3
"""Headless Vertex AI (gemini-4-neon) tool-calling agent runner for Cloud Run sandbox jobs.

Uses keyless GCE Workload Identity ADC tokens and pure Python 3 stdlib to execute
multi-turn research, coding, git, GitHub PR API, and Playwright Chromium verification tasks
inside /workspace with parallel tool batching and pre-cloned git setup.
"""

from __future__ import annotations

import base64
from concurrent.futures import ThreadPoolExecutor
import json
import os
import pathlib
import re
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

BUILTIN_SECRET_PATTERNS = [
    ("private_key_pem", re.compile(r"-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----")),
    ("github_token", re.compile(r"\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})\b")),
    ("google_api_key", re.compile(r"\bAIza[0-9A-Za-z_-]{35}\b")),
    ("webhook_secret", re.compile(r"\bwhsec_[A-Za-z0-9+/=_-]{20,}\b")),
    ("aws_access_key", re.compile(r"\bAKIA[0-9A-Z]{16}\b")),
    ("resend_api_key", re.compile(r"\bre_[A-Za-z0-9_]{20,}\b")),
    ("telegram_bot_token", re.compile(r"\b\d{8,12}:[A-Za-z0-9_-]{35}\b")),
    ("age_secret_key", re.compile(r"\bAGE-SECRET-KEY-1[A-Z0-9]{20,}\b")),
]
SAFE_REPO_RE = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$")
SAFE_BRANCH_RE = re.compile(r"^[A-Za-z0-9._/-]{1,200}$")


def scan_diff_for_leaks(diff_text: str, extra_deny_csv: str = "") -> list:
    """Scan added lines of a unified git diff for hardcoded secrets or private deny-listed terms."""
    deny_terms = [t.strip() for t in (extra_deny_csv or "").split(",") if t.strip()]
    findings = []
    current_file = "<unknown>"
    for line in (diff_text or "").splitlines():
        if line.startswith("+++ b/"):
            current_file = line[6:].strip()
            continue
        if not line.startswith("+") or line.startswith("+++"):
            continue
        added = line[1:]
        for label, pat in BUILTIN_SECRET_PATTERNS:
            if pat.search(added):
                findings.append(f"{current_file}: matched built-in secret pattern '{label}'")
        lower = added.lower()
        for idx, term in enumerate(deny_terms):
            if term.lower() in lower:
                findings.append(f"{current_file}: matched operator deny-list rule #{idx + 1}")
    # Preserve order while deduplicating repeated hits in the same file.
    return list(dict.fromkeys(findings))


def scan_repo_outgoing_diff(repo_dir: pathlib.Path, extra_deny_csv: str = "") -> list:
    """Inspect outgoing commits against origin/HEAD (or root tree) for secret or PII leaks."""
    base_ref = ""
    for candidate in ("origin/main", "origin/master", "origin/HEAD"):
        chk = subprocess.run(
            ["git", "rev-parse", "--verify", "--quiet", candidate],
            cwd=str(repo_dir),
            capture_output=True,
            text=True,
        )
        if chk.returncode == 0:
            base_ref = candidate
            break
    if base_ref:
        diff_cmd = ["git", "diff", f"{base_ref}...HEAD"]
    else:
        diff_cmd = ["git", "show", "--format=", "HEAD"]
    proc = subprocess.run(diff_cmd, cwd=str(repo_dir), capture_output=True, text=True, timeout=30)
    if proc.returncode != 0:
        return [f"git diff inspection failed (fail-closed): {proc.stderr.strip()[:200]}"]
    return scan_diff_for_leaks(proc.stdout, extra_deny_csv)


def install_pre_push_hook(repo_dir: pathlib.Path) -> None:
    """Install a fail-closed .git/hooks/pre-push hook that blocks secrets and operator deny-listed terms."""
    hooks_dir = repo_dir / ".git" / "hooks"
    if not hooks_dir.is_dir():
        return
    runner_path = str(pathlib.Path(__file__).resolve())
    hook_path = hooks_dir / "pre-push"
    hook_script = (
        "#!/usr/bin/env bash\n"
        "set -euo pipefail\n"
        f'exec python3 "{runner_path}" --scan-push "$(git rev-parse --show-toplevel)"\n'
    )
    hook_path.write_text(hook_script, encoding="utf-8")
    os.chmod(hook_path, 0o755)

WORKSPACE = pathlib.Path("/workspace").resolve()
META_TOKEN_URL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
META_PROJECT_URL = "http://metadata.google.internal/computeMetadata/v1/project/project-id"
STATE_LOCK = threading.Lock()


def metadata_get(url: str) -> str:
    req = urllib.request.Request(url, headers={"Metadata-Flavor": "Google"})
    with urllib.request.urlopen(req, timeout=5) as resp:
        return resp.read().decode("utf-8").strip()


def get_access_token() -> str:
    return json.loads(metadata_get(META_TOKEN_URL))["access_token"]


def get_project_id() -> str:
    env_proj = os.environ.get("VERTEX_PROJECT", "").strip() or os.environ.get("GOOGLE_CLOUD_PROJECT", "").strip()
    if env_proj:
        return env_proj
    return metadata_get(META_PROJECT_URL)


def safe_path(rel_or_abs: str) -> pathlib.Path:
    p = pathlib.Path(rel_or_abs)
    if not p.is_absolute():
        p = WORKSPACE / p
    resolved = p.resolve()
    if resolved != WORKSPACE and WORKSPACE not in resolved.parents:
        raise ValueError(f"path escapes /workspace: {rel_or_abs}")
    return resolved


def upload_to_gcs(local_path: pathlib.Path, gs_uri: str, mime: str) -> str:
    if not gs_uri.startswith("gs://"):
        raise ValueError(f"invalid gs uri: {gs_uri}")
    rest = gs_uri[5:]
    bucket, obj = rest.split("/", 1)
    tok = get_access_token()
    url = (
        f"https://storage.googleapis.com/upload/storage/v1/b/"
        f"{urllib.parse.quote(bucket, safe='')}/o?uploadType=media&name={urllib.parse.quote(obj, safe='')}"
    )
    req = urllib.request.Request(
        url,
        data=local_path.read_bytes(),
        method="POST",
        headers={"Authorization": f"Bearer {tok}", "Content-Type": mime},
    )
    with urllib.request.urlopen(req, timeout=120) as resp:
        if resp.status < 200 or resp.status >= 300:
            raise RuntimeError(f"gcs upload status {resp.status}")
    return gs_uri


TOOLS_SPEC = [
    {
        "functionDeclarations": [
            {
                "name": "run_shell",
                "description": "Execute a bash command inside /workspace (for git, tests, builds, ffmpeg, grep, curl). Timeout max 120s. Batch related shell checks with && to minimize turns.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {
                        "command": {"type": "STRING"},
                        "timeout_sec": {"type": "INTEGER"},
                    },
                    "required": ["command"],
                },
            },
            {
                "name": "read_file",
                "description": "Read a UTF-8 text file inside /workspace (optional 1-based start_line and end_line). Emit multiple read_file calls in parallel when inspecting several files.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {
                        "path": {"type": "STRING"},
                        "start_line": {"type": "INTEGER"},
                        "end_line": {"type": "INTEGER"},
                    },
                    "required": ["path"],
                },
            },
            {
                "name": "write_file",
                "description": "Create or overwrite a UTF-8 text file inside /workspace.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {
                        "path": {"type": "STRING"},
                        "content": {"type": "STRING"},
                    },
                    "required": ["path", "content"],
                },
            },
            {
                "name": "edit_file",
                "description": "Replace exact old_text with new_text inside a file in /workspace.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {
                        "path": {"type": "STRING"},
                        "old_text": {"type": "STRING"},
                        "new_text": {"type": "STRING"},
                    },
                    "required": ["path", "old_text", "new_text"],
                },
            },
            {
                "name": "github_pr",
                "description": "Create a Ready-for-Review GitHub Pull Request, update a PR body, post a PR comment, or upload a Visual QA PNG screenshot to an orphan asset branch using GITHUB_TOKEN without writing shell curl scripts.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {
                        "action": {"type": "STRING", "description": "One of: create, update_body, comment, upload_screenshot"},
                        "repo": {"type": "STRING", "description": "owner/repo slug"},
                        "title": {"type": "STRING"},
                        "head": {"type": "STRING", "description": "Feature branch name (for create)"},
                        "base": {"type": "STRING", "description": "Target branch (default main, for create)"},
                        "body": {"type": "STRING", "description": "Markdown PR body or comment body"},
                        "pr_number": {"type": "INTEGER", "description": "PR number (for update_body, comment, or upload_screenshot)"},
                        "draft": {"type": "BOOLEAN", "description": "Defaults to false (Ready-for-Review)"},
                        "screenshot_path": {"type": "STRING", "description": "Workspace PNG path (for upload_screenshot, e.g. graph-desktop.png)"},
                        "caption": {"type": "STRING", "description": "Alt-text caption for Markdown embedding (for upload_screenshot)"},
                        "asset_branch": {"type": "STRING", "description": "Orphan screenshot branch name (default ghostteam-screenshots)"},
                    },
                    "required": ["action", "repo"],
                },
            },
            {
                "name": "playwright_inspect",
                "description": "Open an https:// or http://localhost URL in headless Chromium via Playwright for Visual QA: collects HTTP status, console/page errors, CSP violations, failed requests, horizontal overflow, broken images/SVGs, captures a full-page PNG screenshot, and optionally runs Gemini multimodal vision QA on the screenshot.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {
                        "url": {"type": "STRING"},
                        "screenshot_name": {"type": "STRING"},
                        "viewport": {"type": "STRING", "description": "desktop (1440x900, default) or mobile (390x844)"},
                        "dark_mode": {"type": "BOOLEAN", "description": "Emulate prefers-color-scheme: dark (default false)"},
                        "vision_check": {"type": "BOOLEAN", "description": "Run Gemini multimodal visual QA on the captured PNG (default false)"},
                    },
                    "required": ["url"],
                },
            },
        ]
    }
]


def call_vertex(project: str, location: str, model: str, system_prompt: str, contents: list) -> dict:
    origin = "https://aiplatform.googleapis.com" if location == "global" else f"https://{location}-aiplatform.googleapis.com"
    endpoint = f"{origin}/v1/projects/{project}/locations/{location}/publishers/google/models/{model}:generateContent"
    payload = {
        "systemInstruction": {"parts": [{"text": system_prompt}]},
        "contents": contents,
        "tools": TOOLS_SPEC,
        "generationConfig": {
            "temperature": 0.2,
            "thinkingConfig": {"thinkingLevel": "LOW"},
        },
    }
    encoded = json.dumps(payload).encode("utf-8")
    retryable_codes = {429, 500, 502, 503, 504}
    last_err = None
    for attempt in range(5):
        tok = get_access_token()
        req = urllib.request.Request(
            endpoint,
            data=encoded,
            method="POST",
            headers={"Authorization": f"Bearer {tok}", "Content-Type": "application/json"},
        )
        try:
            with urllib.request.urlopen(req, timeout=180) as resp:
                return json.loads(resp.read().decode("utf-8"))
        except urllib.error.HTTPError as err:
            last_err = err
            err_body = ""
            try:
                err_body = err.read().decode("utf-8", errors="replace").strip()[:1000]
            except Exception:
                pass
            print(f"vertex HTTP {err.code}: {err_body}", file=sys.stderr, flush=True)
            if err.code not in retryable_codes or attempt == 4:
                raise RuntimeError(f"vertex HTTP {err.code}: {err_body or err.reason}") from err
            delay = min(30, 2 ** (attempt + 1))
            print(f"vertex transient HTTP {err.code}; retrying in {delay}s (attempt {attempt + 1}/5)", file=sys.stderr, flush=True)
            time.sleep(delay)
        except (urllib.error.URLError, TimeoutError) as err:
            last_err = err
            if attempt == 4:
                raise
            delay = min(30, 2 ** (attempt + 1))
            print(f"vertex transient network error {err}; retrying in {delay}s (attempt {attempt + 1}/5)", file=sys.stderr, flush=True)
            time.sleep(delay)
    raise last_err


PNG_MAGIC = b"\x89PNG\r\n\x1a\n"
MAX_PR_SCREENSHOT_BYTES = 4 * 1024 * 1024


def _gh_api_json(url: str, method: str, headers: dict, payload: dict | None = None, timeout: int = 30) -> tuple[int, dict]:
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    req = urllib.request.Request(url, data=data, method=method, headers=headers)
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        raw = resp.read().decode("utf-8", errors="replace").strip()
        return resp.status, (json.loads(raw) if raw else {})


def ensure_github_orphan_branch(repo: str, branch: str, headers: dict, api_base: str = "https://api.github.com") -> None:
    ref_url = f"{api_base}/repos/{repo}/git/ref/heads/{urllib.parse.quote(branch, safe='')}"
    try:
        _gh_api_json(ref_url, "GET", headers)
        return
    except urllib.error.HTTPError as err:
        if err.code != 404:
            raise

    readme_b64 = base64.b64encode(
        b"# GhostTeam PR Visual QA Screenshots\n\nOrphan asset branch holding automated Playwright Visual QA screenshots for pull requests.\n"
    ).decode("ascii")
    _, blob = _gh_api_json(
        f"{api_base}/repos/{repo}/git/blobs",
        "POST",
        headers,
        {"content": readme_b64, "encoding": "base64"},
    )
    _, tree = _gh_api_json(
        f"{api_base}/repos/{repo}/git/trees",
        "POST",
        headers,
        {"tree": [{"path": "README.md", "mode": "100644", "type": "blob", "sha": blob["sha"]}]},
    )
    _, commit = _gh_api_json(
        f"{api_base}/repos/{repo}/git/commits",
        "POST",
        headers,
        {"message": "Initialize orphan PR screenshot asset branch", "tree": tree["sha"], "parents": []},
    )
    try:
        _gh_api_json(
            f"{api_base}/repos/{repo}/git/refs",
            "POST",
            headers,
            {"ref": f"refs/heads/{branch}", "sha": commit["sha"]},
        )
    except urllib.error.HTTPError as err:
        # Handle benign race if another worker created the branch concurrently.
        if err.code != 422:
            raise


def upload_pr_screenshot(
    repo: str,
    pr_num: int,
    screenshot_path: str,
    caption: str,
    asset_branch: str,
    headers: dict,
    api_base: str = "https://api.github.com",
    web_base: str = "https://github.com",
) -> dict:
    if pr_num <= 0:
        return {"error": "upload_screenshot requires pr_number > 0"}
    if not screenshot_path:
        return {"error": "upload_screenshot requires screenshot_path"}
    branch = re.sub(r"[^a-zA-Z0-9._/-]+", "-", (asset_branch or "ghostteam-screenshots").strip()).strip("/-")
    if not branch or branch in ("main", "master"):
        return {"error": "asset_branch must be a dedicated non-default branch"}

    shot_file = safe_path(screenshot_path)
    if not shot_file.exists() or not shot_file.is_file():
        return {"error": f"screenshot file not found: {screenshot_path}"}
    raw = shot_file.read_bytes()
    if len(raw) > MAX_PR_SCREENSHOT_BYTES:
        return {"error": f"screenshot exceeds {MAX_PR_SCREENSHOT_BYTES} bytes limit"}
    if not raw.startswith(PNG_MAGIC):
        return {"error": "screenshot file must be a valid PNG image"}

    safe_name = re.sub(r"[^a-zA-Z0-9._-]+", "-", shot_file.name).strip("-")
    if not safe_name.lower().endswith(".png"):
        safe_name = (safe_name or "screenshot") + ".png"
    rel_path = f"pr-{pr_num}/{safe_name}"

    try:
        ensure_github_orphan_branch(repo, branch, headers, api_base=api_base)
        contents_url = f"{api_base}/repos/{repo}/contents/{urllib.parse.quote(rel_path, safe='/')}"
        existing_sha = ""
        try:
            _, existing = _gh_api_json(f"{contents_url}?ref={urllib.parse.quote(branch, safe='')}", "GET", headers)
            existing_sha = str(existing.get("sha", ""))
        except urllib.error.HTTPError as err:
            if err.code != 404:
                raise
        put_payload = {
            "message": f"Add Visual QA screenshot {rel_path}",
            "content": base64.b64encode(raw).decode("ascii"),
            "branch": branch,
        }
        if existing_sha:
            put_payload["sha"] = existing_sha
        status, _ = _gh_api_json(contents_url, "PUT", headers, put_payload)
        image_url = f"{web_base}/{repo}/blob/{urllib.parse.quote(branch, safe='/')}/{urllib.parse.quote(rel_path, safe='/')}?raw=true"
        clean_caption = (caption or safe_name.removesuffix(".png").replace("-", " ")).strip()
        return {
            "status": status,
            "asset_branch": branch,
            "path": rel_path,
            "image_url": image_url,
            "markdown": f"![{clean_caption}]({image_url})",
        }
    except urllib.error.HTTPError as err:
        err_body = err.read().decode("utf-8", errors="replace")[:1200]
        return {"error": f"github HTTP {err.code}: {err_body}"}


def run_github_pr(args: dict, api_base: str = "https://api.github.com", web_base: str = "https://github.com") -> dict:
    token = os.environ.get("GITHUB_TOKEN", "").strip()
    if not token:
        return {"error": "GITHUB_TOKEN is not set in worker environment"}
    action = str(args.get("action", "")).strip().lower()
    repo = str(args.get("repo", "")).strip().strip("/")
    body = str(args.get("body", ""))
    if not SAFE_REPO_RE.match(repo) or ".." in repo:
        return {"error": f"invalid repo slug: {repo}"}

    headers = {
        "Authorization": f"Bearer {token}",
        "Accept": "application/vnd.github+json",
        "Content-Type": "application/json",
        "User-Agent": "ghostteam-worker",
    }
    if action == "upload_screenshot":
        return upload_pr_screenshot(
            repo=repo,
            pr_num=int(args.get("pr_number") or 0),
            screenshot_path=str(args.get("screenshot_path", "")).strip(),
            caption=str(args.get("caption", "")).strip(),
            asset_branch=str(args.get("asset_branch", "") or "ghostteam-screenshots").strip(),
            headers=headers,
            api_base=api_base,
            web_base=web_base,
        )
    if action == "create":
        title = str(args.get("title", "")).strip()
        head = str(args.get("head", "")).strip()
        base = str(args.get("base", "main") or "main").strip()
        draft = bool(args.get("draft", False))
        if not title or not head or not body.strip():
            return {"error": "create requires title, head branch, and body"}
        url = f"{api_base}/repos/{repo}/pulls"
        method = "POST"
        payload = {"title": title, "head": head, "base": base, "body": body, "draft": draft}
    elif action == "update_body":
        pr_num = int(args.get("pr_number") or 0)
        if pr_num <= 0 or not body.strip():
            return {"error": "update_body requires pr_number > 0 and body"}
        url = f"{api_base}/repos/{repo}/pulls/{pr_num}"
        method = "PATCH"
        payload = {"body": body}
    elif action == "comment":
        pr_num = int(args.get("pr_number") or 0)
        if pr_num <= 0 or not body.strip():
            return {"error": "comment requires pr_number > 0 and body"}
        url = f"{api_base}/repos/{repo}/issues/{pr_num}/comments"
        method = "POST"
        payload = {"body": body}
    else:
        return {"error": f"unsupported github_pr action: {action}"}

    req = urllib.request.Request(url, data=json.dumps(payload).encode("utf-8"), method=method, headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            data = json.loads(resp.read().decode("utf-8"))
            return {
                "status": resp.status,
                "html_url": data.get("html_url", ""),
                "number": data.get("number", args.get("pr_number", 0)),
                "draft": data.get("draft", False),
            }
    except urllib.error.HTTPError as err:
        err_body = err.read().decode("utf-8", errors="replace")[:1200]
        return {"error": f"github HTTP {err.code}: {err_body}"}


def call_vertex_vision_qa(shot_file: pathlib.Path, url: str, viewport: str, dark_mode: bool) -> str:
    """Run a concise multimodal Gemini visual QA check on a captured PNG screenshot."""
    raw = shot_file.read_bytes()
    if len(raw) > MAX_PR_SCREENSHOT_BYTES:
        return "skipped: screenshot exceeds 4 MiB vision cap"
    project = get_project_id()
    location = os.environ.get("VERTEX_LOCATION", "global")
    model = os.environ.get("GEMINI_NEON_MODEL") or os.environ.get("VERTEX_NEON_MODEL") or "gemini-4-neon"
    origin = "https://aiplatform.googleapis.com" if location == "global" else f"https://{location}-aiplatform.googleapis.com"
    endpoint = f"{origin}/v1/projects/{project}/locations/{location}/publishers/google/models/{model}:generateContent"
    prompt = (
        f"Inspect this full-page screenshot of {url} (viewport={viewport}, dark_mode={dark_mode}). "
        "Report concisely in <= 4 bullet points: (1) overall visual craft & alignment, "
        "(2) any clipped text, overlapping elements, broken tables/cards, or unreadable contrast, "
        "(3) PASS or NEEDS_FIX verdict."
    )
    payload = {
        "contents": [
            {
                "role": "user",
                "parts": [
                    {"text": prompt},
                    {"inlineData": {"mimeType": "image/png", "data": base64.b64encode(raw).decode("ascii")}},
                ],
            }
        ],
        "generationConfig": {"temperature": 0.1, "thinkingConfig": {"thinkingLevel": "LOW"}},
    }
    tok = get_access_token()
    req = urllib.request.Request(
        endpoint,
        data=json.dumps(payload).encode("utf-8"),
        method="POST",
        headers={"Authorization": f"Bearer {tok}", "Content-Type": "application/json"},
    )
    with urllib.request.urlopen(req, timeout=120) as resp:
        data = json.loads(resp.read().decode("utf-8"))
    parts = ((data.get("candidates") or [{}])[0].get("content") or {}).get("parts") or []
    texts = [p.get("text", "").strip() for p in parts if p.get("text") and not p.get("thought")]
    return "\n".join(texts).strip()


def run_playwright_inspect(
    url: str,
    screenshot_name: str,
    result_gcs_uri: str,
    screenshots_gcs: list,
    viewport: str = "desktop",
    dark_mode: bool = False,
    vision_check: bool = False,
) -> dict:
    parsed_url = urllib.parse.urlparse(url)
    host = (parsed_url.hostname or "").lower()
    if parsed_url.scheme == "https" and host and host not in ("localhost", "127.0.0.1") and not host.endswith(".internal"):
        pass
    elif parsed_url.scheme == "http" and host in ("localhost", "127.0.0.1"):
        pass
    else:
        return {"error": "url must be public https:// or http://localhost"}
    vp_norm = (viewport or "desktop").strip().lower()
    if vp_norm not in ("desktop", "mobile"):
        return {"error": "viewport must be 'desktop' or 'mobile'"}
    width, height = (390, 844) if vp_norm == "mobile" else (1440, 900)
    color_scheme = "dark" if dark_mode else "light"

    shot_file = WORKSPACE / (screenshot_name or "screenshot.png")
    shot_file = safe_path(str(shot_file))
    shot_file.parent.mkdir(parents=True, exist_ok=True)
    node_script = """
const { chromium } = require('playwright');
(async () => {
  const [url, shotPath, wStr, hStr, scheme] = process.argv.slice(1);
  const browser = await chromium.launch({ headless: true });
  const consoleErrors = [];
  const pageErrors = [];
  const failedRequests = [];
  try {
    const context = await browser.newContext({
      viewport: { width: Number(wStr), height: Number(hStr) },
      colorScheme: scheme,
      deviceScaleFactor: 2,
    });
    const page = await context.newPage();
    await page.addInitScript(() => {
      window.__gtCspViolations = [];
      document.addEventListener('securitypolicyviolation', (e) => {
        window.__gtCspViolations.push({
          directive: e.violatedDirective || e.effectiveDirective || '',
          blockedURI: e.blockedURI || '',
        });
      });
    });
    page.on('console', m => { if (m.type() === 'error') consoleErrors.push(m.text()); });
    page.on('pageerror', e => pageErrors.push(String(e)));
    page.on('response', r => { if (r.status() >= 400) failedRequests.push({ status: r.status(), url: r.url() }); });
    page.on('requestfailed', req => failedRequests.push({ status: 0, url: req.url(), failure: (req.failure() || {}).errorText || 'failed' }));
    const resp = await page.goto(url, { waitUntil: 'networkidle', timeout: 30000 }).catch(() =>
      page.goto(url, { waitUntil: 'domcontentloaded', timeout: 30000 })
    );
    await page.waitForTimeout(1000);
    await page.screenshot({ path: shotPath, fullPage: true });
    const metrics = await page.evaluate(() => {
      const docEl = document.documentElement;
      const scrollW = docEl ? docEl.scrollWidth : 0;
      const innerW = window.innerWidth || 0;
      const imgs = Array.from(document.querySelectorAll('img'));
      const brokenImgs = imgs.filter(img => !img.complete || img.naturalWidth === 0).length;
      const svgs = Array.from(document.querySelectorAll('svg'));
      const emptySvgs = svgs.filter(svg => {
        const r = svg.getBoundingClientRect();
        return r.width === 0 || r.height === 0;
      }).length;
      return {
        title: document.title || '',
        text: (document.body ? document.body.innerText : '').slice(0, 6000),
        scroll_width: scrollW,
        inner_width: innerW,
        horizontal_overflow_px: Math.max(0, scrollW - innerW),
        broken_images: brokenImgs,
        empty_svgs: emptySvgs,
        csp_violations: Array.isArray(window.__gtCspViolations) ? window.__gtCspViolations.slice(0, 20) : [],
      };
    });
    console.log(JSON.stringify({
      status: resp ? resp.status() : 0,
      viewport: `${wStr}x${hStr}`,
      color_scheme: scheme,
      console_errors: consoleErrors.slice(0, 20),
      page_errors: pageErrors.slice(0, 20),
      failed_requests: failedRequests.slice(0, 20),
      ...metrics,
    }));
  } finally {
    await browser.close();
  }
})().catch(e => { console.error(String(e)); process.exit(1); });
"""
    proc = subprocess.run(
        ["node", "-e", node_script, url, str(shot_file), str(width), str(height), color_scheme],
        cwd=str(WORKSPACE),
        capture_output=True,
        text=True,
        timeout=90,
    )
    if proc.returncode != 0:
        return {"error": (proc.stderr or proc.stdout)[-2000:]}
    data = json.loads(proc.stdout.strip().splitlines()[-1])
    if shot_file.exists():
        data["screenshot_path"] = str(shot_file.relative_to(WORKSPACE))
        if result_gcs_uri.startswith("gs://"):
            prefix = result_gcs_uri.rsplit("/", 1)[0]
            dst = f"{prefix}/{shot_file.name}"
            try:
                upload_to_gcs(shot_file, dst, "image/png")
                data["screenshot_gcs_uri"] = dst
                with STATE_LOCK:
                    screenshots_gcs.append(dst)
            except Exception as exc:
                data["screenshot_upload_error"] = str(exc)
        if vision_check:
            try:
                data["vision_qa"] = call_vertex_vision_qa(shot_file, url, vp_norm, dark_mode)
            except Exception as exc:
                data["vision_qa_error"] = str(exc)
    return data


def preclone_workspace(payload: dict) -> str:
    """Pre-clone the target repository, switch to the feature branch, and set git author before Turn 1."""
    repo_dir = WORKSPACE / "repo"
    if repo_dir.exists():
        return ""
    repo_url = str(payload.get("repo_url", "")).strip()
    repo_slug = str(payload.get("repo", "")).strip().strip("/")
    branch = str(payload.get("branch", "")).strip()
    mode = str(payload.get("mode", "")).strip()
    submode = str(payload.get("submode", "")).strip()
    token = os.environ.get("GITHUB_TOKEN", "").strip()

    if branch and (not SAFE_BRANCH_RE.match(branch) or branch.startswith("-") or ".." in branch):
        return ""
    if repo_slug and (not SAFE_REPO_RE.match(repo_slug) or ".." in repo_slug):
        return ""
    if not repo_url and repo_slug:
        repo_url = f"https://github.com/{repo_slug}.git"
    if not repo_url.startswith("https://"):
        return ""

    is_rebase = submode == "auto_rebase"
    clone_cmd = ["git"]
    if token:
        auth_b64 = base64.b64encode(f"x-access-token:{token}".encode("utf-8")).decode("ascii")
        clone_cmd += ["-c", f"http.extraHeader=Authorization: Basic {auth_b64}"]
    clone_cmd += ["clone"]
    if not is_rebase:
        clone_cmd += ["--depth", "1"]
    if branch and mode == "self_improve_pr_fix":
        clone_cmd += ["--branch", branch]
    clone_cmd += ["--", repo_url, str(repo_dir)]
    try:
        subprocess.run(clone_cmd, check=True, timeout=120, capture_output=True, text=True)
        if branch and mode != "self_improve_pr_fix":
            subprocess.run(["git", "checkout", "-b", branch], cwd=str(repo_dir), check=True, timeout=30, capture_output=True, text=True)
        author_name = str(payload.get("git_author_name", "")).strip()
        author_email = str(payload.get("git_author_email", "")).strip()
        if author_name:
            subprocess.run(["git", "config", "user.name", author_name], cwd=str(repo_dir), check=True, timeout=15)
        if author_email:
            subprocess.run(["git", "config", "user.email", author_email], cwd=str(repo_dir), check=True, timeout=15)
        install_pre_push_hook(repo_dir)
        notes = [f"Pre-cloned repository into /workspace/repo on branch `{branch or 'default'}`."]
        if is_rebase:
            notes.append("Full git history and origin/main are already available for rebase; do NOT run git fetch --unshallow.")
        if author_name and author_email:
            notes.append(f"Pre-configured git author `{author_name} <{author_email}>`.")
        notes.append("Do NOT run git clone or git checkout -b again; start inspecting and editing directly.")
        return " ".join(notes)
    except Exception as exc:
        err_str = str(exc)
        if token:
            err_str = err_str.replace(token, "[REDACTED]")
        print(f"preclone warning (agent can still clone manually): {err_str}", file=sys.stderr, flush=True)
        return ""


def execute_tool(name: str, args: dict, state: dict) -> dict:
    try:
        if name == "run_shell":
            cmd = str(args.get("command", "")).strip()
            timeout = min(max(int(args.get("timeout_sec") or 60), 5), 120)
            with STATE_LOCK:
                state["commands_run"].append(cmd)
            proc = subprocess.run(
                ["bash", "-lc", cmd],
                cwd=str(WORKSPACE),
                capture_output=True,
                text=True,
                timeout=timeout,
            )
            return {
                "exit_code": proc.returncode,
                "stdout": proc.stdout[-8000:],
                "stderr": proc.stderr[-4000:],
            }
        if name == "read_file":
            p = safe_path(str(args["path"]))
            lines = p.read_text(encoding="utf-8", errors="replace").splitlines()
            start = max(int(args.get("start_line") or 1) - 1, 0)
            end = min(int(args.get("end_line") or (start + 400)), len(lines))
            return {"path": str(p), "total_lines": len(lines), "content": "\n".join(lines[start:end])[:24000]}
        if name == "write_file":
            p = safe_path(str(args["path"]))
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_text(str(args["content"]), encoding="utf-8")
            with STATE_LOCK:
                state["files_written"].append(str(p.relative_to(WORKSPACE)))
            return {"status": "written", "path": str(p.relative_to(WORKSPACE))}
        if name == "edit_file":
            p = safe_path(str(args["path"]))
            raw = p.read_text(encoding="utf-8")
            old = str(args["old_text"])
            new = str(args["new_text"])
            if old not in raw:
                return {"error": "old_text not found in file"}
            p.write_text(raw.replace(old, new, 1), encoding="utf-8")
            with STATE_LOCK:
                state["files_written"].append(str(p.relative_to(WORKSPACE)))
            return {"status": "edited", "path": str(p.relative_to(WORKSPACE))}
        if name == "github_pr":
            return run_github_pr(args)
        if name == "playwright_inspect":
            return run_playwright_inspect(
                str(args["url"]),
                str(args.get("screenshot_name") or "screenshot.png"),
                state["result_gcs_uri"],
                state["screenshots_gcs"],
                viewport=str(args.get("viewport") or "desktop"),
                dark_mode=bool(args.get("dark_mode", False)),
                vision_check=bool(args.get("vision_check", False)),
            )
        return {"error": f"unknown tool: {name}"}
    except Exception as exc:
        return {"error": str(exc)}


def init_github_app_token() -> bool:
    """Mint a short-lived GitHub App installation token when GITHUB_APP_* credentials are configured."""
    app_id = os.environ.get("GITHUB_APP_ID", "").strip()
    inst_id = os.environ.get("GITHUB_APP_INSTALLATION_ID", "").strip()
    pem_raw = os.environ.get("GITHUB_APP_PRIVATE_KEY", "").strip()
    pem_path = os.environ.get("GITHUB_APP_PRIVATE_KEY_PATH", "").strip()
    if not app_id or not inst_id or (not pem_raw and not pem_path):
        return False
    tmp_pem = None
    try:
        key_file = pem_path
        if not key_file:
            if "\\n" in pem_raw and "\n" not in pem_raw:
                pem_raw = pem_raw.replace("\\n", "\n")
            fd, tmp_pem = tempfile.mkstemp(prefix="ghapp-", suffix=".pem")
            os.chmod(tmp_pem, 0o600)
            with os.fdopen(fd, "w", encoding="utf-8") as f:
                f.write(pem_raw)
                if not pem_raw.endswith("\n"):
                    f.write("\n")
            key_file = tmp_pem

        def b64u(data: bytes) -> str:
            return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")

        now = int(time.time())
        header = b64u(json.dumps({"alg": "RS256", "typ": "JWT"}).encode("utf-8"))
        claims = b64u(json.dumps({"iat": now - 60, "exp": now + 540, "iss": app_id}).encode("utf-8"))
        signing_input = f"{header}.{claims}".encode("ascii")
        sig = subprocess.check_output(["openssl", "dgst", "-sha256", "-sign", key_file], input=signing_input, timeout=15)
        jwt_tok = f"{header}.{claims}.{b64u(sig)}"

        url = f"https://api.github.com/app/installations/{urllib.parse.quote(inst_id, safe='')}/access_tokens"
        req = urllib.request.Request(
            url,
            method="POST",
            headers={
                "Authorization": f"Bearer {jwt_tok}",
                "Accept": "application/vnd.github+json",
                "X-GitHub-Api-Version": "2022-11-28",
                "User-Agent": "ghostteam-worker",
            },
        )
        with urllib.request.urlopen(req, timeout=20) as resp:
            data = json.loads(resp.read().decode("utf-8"))
        inst_tok = str(data.get("token", "")).strip()
        if inst_tok:
            os.environ["GITHUB_TOKEN"] = inst_tok
            print(f"github app installation token minted cleanly (app_id={app_id}, installation_id={inst_id})", file=sys.stderr, flush=True)
            return True
    except Exception as exc:
        print(f"github app token mint warning (falling back to static GITHUB_TOKEN): {exc}", file=sys.stderr, flush=True)
    finally:
        # Always scrub the long-lived private key PEM from os.environ before LLM run_shell executes.
        os.environ.pop("GITHUB_APP_PRIVATE_KEY", None)
        if tmp_pem and os.path.exists(tmp_pem):
            try:
                os.remove(tmp_pem)
            except OSError:
                pass
    return False


def compact_history_tool_outputs(contents: list, keep_recent_turns: int = 4, max_field_chars: int = 800) -> int:
    """Compact oversized read_file/run_shell fields in older tool-response turns to cap multi-turn prompt bloat.

    Preserves exact functionResponse part counts and leaves the most recent `keep_recent_turns`
    tool-response turns intact. Returns the number of fields compacted.
    """
    tool_turn_indices = [
        idx
        for idx, msg in enumerate(contents)
        if isinstance(msg, dict)
        and msg.get("role") == "user"
        and isinstance(msg.get("parts"), list)
        and any(isinstance(p, dict) and "functionResponse" in p for p in msg["parts"])
    ]
    if len(tool_turn_indices) <= keep_recent_turns:
        return 0
    compact_indices = tool_turn_indices[:-keep_recent_turns] if keep_recent_turns > 0 else tool_turn_indices
    compacted = 0
    half = max(80, (max_field_chars - 100) // 2)
    for idx in compact_indices:
        for part in contents[idx].get("parts") or []:
            fr = part.get("functionResponse") if isinstance(part, dict) else None
            resp = fr.get("response") if isinstance(fr, dict) else None
            if not isinstance(resp, dict):
                continue
            for field in ("content", "stdout", "stderr"):
                val = resp.get(field)
                if isinstance(val, str) and len(val) > max_field_chars and "chars from earlier turn; original" not in val:
                    omitted = len(val) - (half * 2)
                    if omitted > 40:
                        resp[field] = (
                            f"{val[:half]}\n... [compacted {omitted} chars from earlier turn; "
                            f"original {len(val)} chars] ...\n{val[-half:]}"
                        )
                        compacted += 1
    return compacted


def attach_turn_budget_notice(fn_responses: list, remaining: int, max_turns: int) -> None:
    """Attach a wrap-up notice inside the last functionResponse payload without altering part count.

    Vertex AI requires len(functionResponse parts) == len(functionCall parts); appending a bare text
    part to a functionResponse turn triggers HTTP 400 Bad Request.
    """
    if remaining not in (8, 3) or not fn_responses:
        return
    last = fn_responses[-1]
    fr = last.get("functionResponse")
    if isinstance(fr, dict) and isinstance(fr.get("response"), dict):
        fr["response"]["_turn_budget_notice"] = (
            f"Only {remaining} turns remaining out of {max_turns}. "
            "Finish verification tests, git commit, git push, and open the GitHub PR via github_pr now so your work is not lost."
        )


def main() -> int:
    if len(sys.argv) >= 3 and sys.argv[1] == "--scan-push":
        repo_dir = pathlib.Path(sys.argv[2]).resolve()
        findings = scan_repo_outgoing_diff(repo_dir, os.environ.get("PUBLIC_REPO_DENY_PATTERNS", ""))
        if findings:
            print("PRE-PUSH LEAK GUARD BLOCKED PUSH (fail-closed):", file=sys.stderr)
            for item in findings:
                print(f"  - {item}", file=sys.stderr)
            print("Remove all secrets and private organization identifiers before pushing.", file=sys.stderr)
            return 1
        return 0
    if len(sys.argv) < 2:
        print("usage: agent_runner.py <result_file>", file=sys.stderr)
        return 2
    result_file = pathlib.Path(sys.argv[1])
    task_id = os.environ.get("TASK_ID", "task-local")
    result_gcs_uri = os.environ.get("RESULT_GCS_URI", "")
    payload = json.loads(os.environ.get("TASK_PAYLOAD_JSON", "{}") or "{}")

    objective = str(payload.get("objective", "")).strip()
    if not objective:
        raise SystemExit("agent_task requires payload.objective")
    max_turns = min(max(int(payload.get("max_turns") or 40), 1), 90)
    model = os.environ.get("GEMINI_NEON_MODEL") or os.environ.get("VERTEX_NEON_MODEL") or "gemini-4-neon"
    location = os.environ.get("VERTEX_LOCATION", "global")
    project = get_project_id()

    init_github_app_token()
    preclone_note = preclone_workspace(payload)

    system_prompt = (
        "You are an autonomous GhostTeam sandbox engineering and browser-verification agent running inside an isolated Linux container (/workspace). "
        "You have bash, file read/write/edit, native github_pr, git, buf, ffmpeg, and headless Playwright Chromium tools. "
        "EFFICIENCY RULE: Batch independent read_file and grep/shell tool calls in parallel within a single turn (multiple tool calls execute concurrently). "
        "Use the native github_pr tool to create Ready-for-Review PRs, update PR bodies, post PR comments, and upload Visual QA PNG screenshots (`action='upload_screenshot'`) to an orphan asset branch instead of writing ad-hoc curl or Python HTTP scripts. "
        "For UI/template/CSS/web route changes, run `playwright_inspect` with desktop, mobile, and `dark_mode=true` plus `vision_check=true` against a local server, verify zero console errors, zero CSP violations, and zero horizontal overflow, then embed uploaded screenshots in the PR. "
        "Manage your turn budget proactively: reserve the final 5 to 8 turns to run full verification tests, commit, push the branch, and open the GitHub PR before running out of turns. "
        "Verify every claim by executing commands or inspecting rendered pages before reporting completion. "
        "When finished, return a concise, concrete final report summarizing what you verified, changed, or discovered."
    )
    user_text = f"Objective:\n{objective}"
    if preclone_note:
        user_text = f"Workspace Setup:\n{preclone_note}\n\n{user_text}"
    contents = [{"role": "user", "parts": [{"text": user_text}]}]
    state = {
        "commands_run": [],
        "files_written": [],
        "screenshots_gcs": [],
        "result_gcs_uri": result_gcs_uri,
    }

    final_text = ""
    turns_used = 0
    exhausted_turns = False
    status = "ok"
    err_msg = ""
    try:
        for turn in range(1, max_turns + 1):
            turns_used = turn
            compact_history_tool_outputs(contents)
            resp = call_vertex(project, location, model, system_prompt, contents)
            candidates = resp.get("candidates") or []
            if not candidates:
                final_text = "No candidate returned by Vertex AI."
                break
            model_content = candidates[0].get("content") or {}
            parts = model_content.get("parts") or []
            contents.append({"role": "model", "parts": parts})

            fn_calls = [p["functionCall"] for p in parts if "functionCall" in p]
            if not fn_calls:
                texts = [p.get("text", "") for p in parts if p.get("text") and not p.get("thought")]
                final_text = "\n".join(texts).strip()
                break

            # Execute independent read_file calls concurrently; serialize mutating tools (run_shell, write_file, edit_file, github_pr).
            can_parallel = len(fn_calls) > 1 and all(fc.get("name") == "read_file" for fc in fn_calls)
            if can_parallel:
                with ThreadPoolExecutor(max_workers=min(8, len(fn_calls))) as pool:
                    futures = [pool.submit(execute_tool, fc.get("name", ""), fc.get("args") or {}, state) for fc in fn_calls]
                    fn_responses = [
                        {"functionResponse": {"name": fc.get("name", ""), "response": fut.result()}}
                        for fc, fut in zip(fn_calls, futures)
                    ]
            else:
                fn_responses = []
                for fc in fn_calls:
                    name = fc.get("name", "")
                    args = fc.get("args") or {}
                    res = execute_tool(name, args, state)
                    fn_responses.append({"functionResponse": {"name": name, "response": res}})

            remaining = max_turns - turn
            if remaining in (8, 3):
                attach_turn_budget_notice(fn_responses, remaining, max_turns)
            elif remaining == 0:
                exhausted_turns = True
            contents.append({"role": "user", "parts": fn_responses})
    except Exception as exc:
        status = "error"
        err_msg = f"Worker failed on turn {turns_used}: {exc}"
        final_text = err_msg
        print(err_msg, file=sys.stderr, flush=True)

    files_written = sorted(set(state["files_written"]))
    if status == "ok" and exhausted_turns and not final_text:
        status = "incomplete"
        err_msg = f"Worker reached max_turns ({max_turns}) before completing final summary/PR (modified {len(files_written)} files)."
        final_text = err_msg

    output = {
        "status": status,
        "error": err_msg,
        "task_id": task_id,
        "kind": "agent_task",
        "model": model,
        "turns_used": turns_used,
        "max_turns": max_turns,
        "summary": final_text,
        "commands_run": state["commands_run"],
        "files_written": files_written,
        "screenshots_gcs": state["screenshots_gcs"],
    }
    result_file.write_text(json.dumps(output, indent=2), encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

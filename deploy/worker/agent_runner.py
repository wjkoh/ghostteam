#!/usr/bin/env python3
"""Headless Vertex AI (gemini-4-neon) tool-calling agent runner for Cloud Run sandbox jobs.

Uses keyless GCE Workload Identity ADC tokens and pure Python 3 stdlib to execute
multi-turn research, coding, git, and Playwright Chromium verification tasks inside /workspace.
"""

import json
import os
import pathlib
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

WORKSPACE = pathlib.Path("/workspace").resolve()
META_TOKEN_URL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
META_PROJECT_URL = "http://metadata.google.internal/computeMetadata/v1/project/project-id"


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
                "description": "Execute a bash command inside /workspace (for git, tests, builds, ffmpeg, grep, curl). Timeout max 120s.",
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
                "description": "Read a UTF-8 text file inside /workspace (optional 1-based start_line and end_line).",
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
                "name": "playwright_inspect",
                "description": "Open an https:// or http://localhost URL in headless Chromium via Playwright, collect HTTP status, page title, console errors, visible text, and capture a PNG screenshot.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {
                        "url": {"type": "STRING"},
                        "screenshot_name": {"type": "STRING"},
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
            if err.code not in retryable_codes or attempt == 4:
                raise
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


def run_playwright_inspect(url: str, screenshot_name: str, result_gcs_uri: str, screenshots_gcs: list) -> dict:
    if not (url.startswith("https://") or url.startswith("http://127.0.0.1") or url.startswith("http://localhost")):
        return {"error": "url must be https:// or http://localhost"}
    shot_file = WORKSPACE / (screenshot_name or "screenshot.png")
    shot_file = safe_path(str(shot_file))
    node_script = """
const { chromium } = require('playwright');
const fs = require('fs');
(async () => {
  const [url, shotPath] = process.argv.slice(1);
  const browser = await chromium.launch({ headless: true });
  const errors = [];
  try {
    const page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
    page.on('console', m => { if (m.type() === 'error') errors.push(m.text()); });
    page.on('pageerror', e => errors.push(String(e)));
    const resp = await page.goto(url, { waitUntil: 'domcontentloaded', timeout: 30000 });
    await page.waitForTimeout(1500);
    await page.screenshot({ path: shotPath, fullPage: true });
    const title = await page.title();
    const text = await page.evaluate(() => (document.body ? document.body.innerText : '').slice(0, 8000));
    console.log(JSON.stringify({ status: resp ? resp.status() : 0, title, console_errors: errors, text }));
  } finally {
    await browser.close();
  }
})().catch(e => { console.error(String(e)); process.exit(1); });
"""
    proc = subprocess.run(
        ["node", "-e", node_script, url, str(shot_file)],
        cwd=str(WORKSPACE),
        capture_output=True,
        text=True,
        timeout=90,
    )
    if proc.returncode != 0:
        return {"error": (proc.stderr or proc.stdout)[-2000:]}
    data = json.loads(proc.stdout.strip().splitlines()[-1])
    if shot_file.exists() and result_gcs_uri.startswith("gs://"):
        prefix = result_gcs_uri.rsplit("/", 1)[0]
        dst = f"{prefix}/{shot_file.name}"
        try:
            upload_to_gcs(shot_file, dst, "image/png")
            data["screenshot_gcs_uri"] = dst
            screenshots_gcs.append(dst)
        except Exception as exc:
            data["screenshot_upload_error"] = str(exc)
    return data


def execute_tool(name: str, args: dict, state: dict) -> dict:
    try:
        if name == "run_shell":
            cmd = str(args.get("command", "")).strip()
            timeout = min(max(int(args.get("timeout_sec") or 60), 5), 120)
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
            state["files_written"].append(str(p.relative_to(WORKSPACE)))
            return {"status": "edited", "path": str(p.relative_to(WORKSPACE))}
        if name == "playwright_inspect":
            return run_playwright_inspect(
                str(args["url"]),
                str(args.get("screenshot_name") or "screenshot.png"),
                state["result_gcs_uri"],
                state["screenshots_gcs"],
            )
        return {"error": f"unknown tool: {name}"}
    except Exception as exc:
        return {"error": str(exc)}


def main() -> int:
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
    max_turns = min(max(int(payload.get("max_turns") or 20), 1), 40)
    model = os.environ.get("VERTEX_NEON_MODEL", "gemini-4-neon")
    location = os.environ.get("VERTEX_LOCATION", "global")
    project = get_project_id()

    repo_url = str(payload.get("repo_url", "")).strip()
    branch = str(payload.get("branch", "")).strip()
    if repo_url.startswith("https://"):
        clone_cmd = ["git", "clone", "--depth", "1"]
        if branch:
            clone_cmd += ["--branch", branch]
        clone_cmd += [repo_url, str(WORKSPACE / "repo")]
        subprocess.run(clone_cmd, check=True, timeout=120)

    system_prompt = (
        "You are an autonomous GhostTeam sandbox engineering and browser-verification agent running inside an isolated Linux container (/workspace). "
        "You have bash, file read/write/edit, git, ffmpeg, and headless Playwright Chromium tools. "
        "Verify every claim by executing commands or inspecting rendered pages before reporting completion. "
        "When finished, return a concise, concrete final report summarizing what you verified, changed, or discovered."
    )
    contents = [{"role": "user", "parts": [{"text": f"Objective:\n{objective}"}]}]
    state = {
        "commands_run": [],
        "files_written": [],
        "screenshots_gcs": [],
        "result_gcs_uri": result_gcs_uri,
    }

    final_text = ""
    turns_used = 0
    for turn in range(1, max_turns + 1):
        turns_used = turn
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

        fn_responses = []
        for fc in fn_calls:
            name = fc.get("name", "")
            args = fc.get("args") or {}
            res = execute_tool(name, args, state)
            fn_responses.append({"functionResponse": {"name": name, "response": res}})
        contents.append({"role": "user", "parts": fn_responses})

    output = {
        "status": "ok",
        "task_id": task_id,
        "kind": "agent_task",
        "model": model,
        "turns_used": turns_used,
        "summary": final_text,
        "commands_run": state["commands_run"],
        "files_written": sorted(set(state["files_written"])),
        "screenshots_gcs": state["screenshots_gcs"],
    }
    result_file.write_text(json.dumps(output, indent=2), encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

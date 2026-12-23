#!/usr/bin/env python3
"""Offline unit tests for deploy/worker/agent_runner.py pre-push secret and PII leak guard."""

import os
import pathlib
import subprocess
import tempfile
import unittest

import agent_runner


class TestPrePushLeakGuard(unittest.TestCase):
    def test_clean_oss_diff_passes(self):
        diff = (
            "+++ b/internal/demo/clean.go\n"
            "+package demo\n"
            "+// Generic example using Alice Smith and example.com.\n"
        )
        self.assertEqual(agent_runner.scan_diff_for_leaks(diff, "SecretCorp,private.internal"), [])

    def test_builtin_secret_patterns_blocked_without_echoing_value(self):
        secret_tok = "ghp_" + "A" * 36
        pem_header = "-----BEGIN " + "RSA " + "PRIVATE KEY-----"
        diff = (
            "+++ b/config.go\n"
            f"+const tok = \"{secret_tok}\"\n"
            f"+const pem = \"{pem_header}\"\n"
            "+const tg = \"123456789:ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghi\"\n"
            "+const age = \"" + "AGE-SECRET-KEY-" + "1" + ("Q" * 28) + "\"\n"
        )
        findings = agent_runner.scan_diff_for_leaks(diff)
        self.assertEqual(len(findings), 4)
        joined = "\n".join(findings)
        self.assertIn("github_token", joined)
        self.assertIn("private_key_pem", joined)
        self.assertIn("telegram_bot_token", joined)
        self.assertIn("age_secret_key", joined)
        self.assertNotIn(secret_tok, joined)

    def test_operator_deny_list_case_insensitive_and_ignores_deletions(self):
        diff = (
            "+++ b/docs/notes.md\n"
            "-Removed legacy InternalOrgName mention.\n"
            "+Clean public example.\n"
        )
        self.assertEqual(agent_runner.scan_diff_for_leaks(diff, "internalorgname,secret.corp"), [])

        bad_diff = (
            "+++ b/docs/notes.md\n"
            "+Leaked InternalOrgName reference.\n"
        )
        findings = agent_runner.scan_diff_for_leaks(bad_diff, "internalorgname,secret.corp")
        self.assertEqual(findings, ["docs/notes.md: matched operator deny-list rule #1"])

    def test_git_hook_blocks_push_fail_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            bare = root / "remote.git"
            work = root / "work"
            subprocess.run(["git", "init", "--bare", str(bare)], check=True, capture_output=True)
            subprocess.run(["git", "clone", str(bare), str(work)], check=True, capture_output=True)
            subprocess.run(["git", "config", "user.name", "Alice Smith"], cwd=work, check=True)
            subprocess.run(["git", "config", "user.email", "alice@example.com"], cwd=work, check=True)
            (work / "README.md").write_text("# Clean Repo\n", encoding="utf-8")
            subprocess.run(["git", "add", "README.md"], cwd=work, check=True)
            subprocess.run(["git", "commit", "-m", "init"], cwd=work, check=True, capture_output=True)
            subprocess.run(["git", "branch", "-M", "main"], cwd=work, check=True)
            subprocess.run(["git", "push", "-u", "origin", "main"], cwd=work, check=True, capture_output=True)

            agent_runner.install_pre_push_hook(work)

            subprocess.run(["git", "checkout", "-b", "feat/leak-test"], cwd=work, check=True, capture_output=True)
            (work / "leak.txt").write_text("accidental PrivateCorpName detail\n", encoding="utf-8")
            subprocess.run(["git", "add", "leak.txt"], cwd=work, check=True)
            subprocess.run(["git", "commit", "-m", "bad commit"], cwd=work, check=True, capture_output=True)

            env = os.environ.copy()
            env["PUBLIC_REPO_DENY_PATTERNS"] = "privatecorpname,confidential.internal"
            blocked = subprocess.run(
                ["git", "push", "origin", "feat/leak-test"],
                cwd=work,
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(blocked.returncode, 0)
            self.assertIn("PRE-PUSH LEAK GUARD BLOCKED PUSH", blocked.stderr)

            # Fix the leak and verify clean push succeeds.
            (work / "leak.txt").write_text("sanitized Acme Corp example\n", encoding="utf-8")
            subprocess.run(["git", "add", "leak.txt"], cwd=work, check=True)
            subprocess.run(["git", "commit", "--amend", "--no-edit"], cwd=work, check=True, capture_output=True)
            ok = subprocess.run(
                ["git", "push", "origin", "feat/leak-test"],
                cwd=work,
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(ok.returncode, 0, ok.stderr)

    def test_turn_budget_notice_preserves_function_response_part_count(self):
        fn_responses = [
            {"functionResponse": {"name": "read_file", "response": {"content": "hello"}}},
            {"functionResponse": {"name": "run_shell", "response": {"exit_code": 0}}},
        ]
        agent_runner.attach_turn_budget_notice(fn_responses, remaining=8, max_turns=75)
        self.assertEqual(len(fn_responses), 2)
        self.assertIn("Only 8 turns remaining", fn_responses[-1]["functionResponse"]["response"]["_turn_budget_notice"])
        self.assertNotIn("_turn_budget_notice", fn_responses[0]["functionResponse"]["response"])

    def test_upload_pr_screenshot_creates_orphan_branch_and_uploads_png(self):
        import http.server
        import json
        import threading

        state = {"ref_exists": False, "created_orphan": False, "put_count": 0, "last_put_sha": None}

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, format, *args):
                return

            def _send(self, code, obj):
                raw = json.dumps(obj).encode("utf-8")
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_GET(self):
                if self.path == "/repos/acme/book/git/ref/heads/ghostteam-screenshots":
                    if state["ref_exists"]:
                        self._send(200, {"ref": "refs/heads/ghostteam-screenshots"})
                    else:
                        self._send(404, {"message": "Not Found"})
                elif self.path.startswith("/repos/acme/book/contents/pr-2/graph-desktop.png"):
                    if state["put_count"] > 0:
                        self._send(200, {"sha": "existing_blob_sha"})
                    else:
                        self._send(404, {"message": "Not Found"})
                else:
                    self._send(404, {"message": "Not Found"})

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0"))
                body = json.loads(self.rfile.read(length).decode("utf-8"))
                if self.path == "/repos/acme/book/git/blobs":
                    self._send(201, {"sha": "blob_readme"})
                elif self.path == "/repos/acme/book/git/trees":
                    self._send(201, {"sha": "tree_orphan"})
                elif self.path == "/repos/acme/book/git/commits":
                    if body.get("parents") == []:
                        state["created_orphan"] = True
                    self._send(201, {"sha": "commit_orphan"})
                elif self.path == "/repos/acme/book/git/refs":
                    state["ref_exists"] = True
                    self._send(201, {"ref": body.get("ref")})
                else:
                    self._send(404, {"message": "Not Found"})

            def do_PUT(self):
                length = int(self.headers.get("Content-Length", "0"))
                body = json.loads(self.rfile.read(length).decode("utf-8"))
                state["put_count"] += 1
                state["last_put_sha"] = body.get("sha")
                self._send(201 if state["put_count"] == 1 else 200, {"content": {"path": "pr-2/graph-desktop.png"}})

        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        port = srv.server_address[1]
        thread = threading.Thread(target=srv.serve_forever, daemon=True)
        thread.start()
        orig_ws = agent_runner.WORKSPACE
        try:
            with tempfile.TemporaryDirectory() as tmp:
                agent_runner.WORKSPACE = pathlib.Path(tmp).resolve()
                png = agent_runner.WORKSPACE / "graph-desktop.png"
                png.write_bytes(agent_runner.PNG_MAGIC + b"\x00\x00\x00\rIHDRfake")
                bad = agent_runner.WORKSPACE / "not-png.txt"
                bad.write_text("hello", encoding="utf-8")

                headers = {"Authorization": "Bearer test", "Content-Type": "application/json"}
                api_base = f"http://127.0.0.1:{port}"

                # Non-PNG rejected.
                err_bad = agent_runner.upload_pr_screenshot("acme/book", 2, "not-png.txt", "Bad", "ghostteam-screenshots", headers, api_base=api_base)
                self.assertIn("valid PNG", err_bad["error"])

                # Default branch rejected.
                err_main = agent_runner.upload_pr_screenshot("acme/book", 2, "graph-desktop.png", "Graph", "main", headers, api_base=api_base)
                self.assertIn("non-default branch", err_main["error"])

                # First upload creates orphan branch and uploads PNG.
                res1 = agent_runner.upload_pr_screenshot("acme/book", 2, "graph-desktop.png", "Graph Desktop", "ghostteam-screenshots", headers, api_base=api_base)
                self.assertTrue(state["created_orphan"])
                self.assertEqual(res1["path"], "pr-2/graph-desktop.png")
                self.assertEqual(
                    res1["markdown"],
                    "![Graph Desktop](https://github.com/acme/book/blob/ghostteam-screenshots/pr-2/graph-desktop.png?raw=true)",
                )

                # Second upload reuses branch and passes existing sha idempotently.
                res2 = agent_runner.upload_pr_screenshot("acme/book", 2, "graph-desktop.png", "Graph Desktop", "ghostteam-screenshots", headers, api_base=api_base)
                self.assertEqual(state["last_put_sha"], "existing_blob_sha")
                self.assertEqual(res2["status"], 200)
        finally:
            agent_runner.WORKSPACE = orig_ws
            srv.shutdown()
            srv.server_close()

    def test_playwright_inspect_rejects_invalid_viewport(self):
        res = agent_runner.run_playwright_inspect("http://127.0.0.1:8090/graph", "shot.png", "", [], viewport="tablet")
        self.assertIn("viewport must be", res["error"])

    def test_security_audit_worker_guards(self):
        # 1. Spoofed localhost hostnames and metadata internal hosts rejected by playwright_inspect.
        for bad_url in (
            "http://localhost.evil.com/steal",
            "http://127.0.0.1.nip.io/steal",
            "https://metadata.google.internal/computeMetadata/v1/",
            "http://169.254.169.254/latest/meta-data/",
        ):
            res = agent_runner.run_playwright_inspect(bad_url, "shot.png", "", [])
            self.assertIn("error", res, f"expected error for unsafe URL {bad_url}")

        # 2. Path traversal in repo slug rejected by run_github_pr.
        orig_tok = os.environ.get("GITHUB_TOKEN")
        os.environ["GITHUB_TOKEN"] = "ghs_dummy"
        try:
            res = agent_runner.run_github_pr({"action": "comment", "repo": "acme/demo/../../orgs/x", "body": "hi"})
            self.assertIn("invalid repo slug", res.get("error", ""))
        finally:
            if orig_tok is None:
                os.environ.pop("GITHUB_TOKEN", None)
            else:
                os.environ["GITHUB_TOKEN"] = orig_tok

        # 3. init_github_app_token always scrubs GITHUB_APP_PRIVATE_KEY from os.environ even on error.
        os.environ["GITHUB_APP_ID"] = "123"
        os.environ["GITHUB_APP_INSTALLATION_ID"] = "456"
        os.environ["GITHUB_APP_PRIVATE_KEY"] = "NOT_A_VALID_PEM"
        try:
            self.assertFalse(agent_runner.init_github_app_token())
            self.assertNotIn("GITHUB_APP_PRIVATE_KEY", os.environ)
        finally:
            os.environ.pop("GITHUB_APP_ID", None)
            os.environ.pop("GITHUB_APP_INSTALLATION_ID", None)
            os.environ.pop("GITHUB_APP_PRIVATE_KEY", None)

        # 4. Google API keys and Resend webhook secrets caught by scan_diff_for_leaks.
        diff = (
            "+++ b/config.go\n"
            "+key := \"AIza" + ("B" * 35) + "\"\n"
            "+sec := \"whsec_" + ("C" * 24) + "\"\n"
        )
        findings = agent_runner.scan_diff_for_leaks(diff)
        joined = "\n".join(findings)
        self.assertIn("google_api_key", joined)
        self.assertIn("webhook_secret", joined)

    def test_compact_history_tool_outputs_preserves_recent_and_part_counts(self):
        big_file = "A" * 1200 + "\nMIDDLE_SECTION\n" + "Z" * 1200
        big_stdout = "OUT_HEAD " * 150 + "OUT_TAIL " * 150
        contents = [
            {"role": "user", "parts": [{"text": "Objective: fix bug"}]},
            {
                "role": "user",
                "parts": [
                    {"functionResponse": {"name": "read_file", "response": {"path": "a.go", "content": big_file}}},
                    {"functionResponse": {"name": "run_shell", "response": {"exit_code": 0, "stdout": big_stdout, "stderr": "short err"}}},
                ],
            },
            {
                "role": "user",
                "parts": [
                    {"functionResponse": {"name": "read_file", "response": {"path": "b.go", "content": big_file}}},
                ],
            },
            {
                "role": "user",
                "parts": [
                    {"functionResponse": {"name": "run_shell", "response": {"exit_code": 0, "stdout": big_stdout, "stderr": ""}}},
                ],
            },
        ]
        compacted = agent_runner.compact_history_tool_outputs(contents, keep_recent_turns=2, max_field_chars=600)
        self.assertEqual(compacted, 2)
        # Oldest tool turn compacted, preserving exact 2-part functionResponse count and small stderr.
        old_parts = contents[1]["parts"]
        self.assertEqual(len(old_parts), 2)
        old_content = old_parts[0]["functionResponse"]["response"]["content"]
        self.assertIn("compacted", old_content)
        self.assertLess(len(old_content), len(big_file))
        self.assertIn("compacted", old_parts[1]["functionResponse"]["response"]["stdout"])
        self.assertEqual(old_parts[1]["functionResponse"]["response"]["stderr"], "short err")
        # Recent 2 tool turns untouched.
        self.assertEqual(contents[2]["parts"][0]["functionResponse"]["response"]["content"], big_file)
        self.assertEqual(contents[3]["parts"][0]["functionResponse"]["response"]["stdout"], big_stdout)
        # Second pass is idempotent.
        self.assertEqual(agent_runner.compact_history_tool_outputs(contents, keep_recent_turns=2, max_field_chars=600), 0)

    def test_preclone_workspace_auto_rebase_omits_shallow_depth(self):
        captured = []
        orig_run = agent_runner.subprocess.run
        orig_ws = agent_runner.WORKSPACE
        orig_hook = agent_runner.install_pre_push_hook

        def fake_run(cmd, *args, **kwargs):
            captured.append(list(cmd))
            return subprocess.CompletedProcess(cmd, 0, stdout="", stderr="")

        with tempfile.TemporaryDirectory() as tmp:
            agent_runner.WORKSPACE = pathlib.Path(tmp).resolve()
            agent_runner.subprocess.run = fake_run
            agent_runner.install_pre_push_hook = lambda _dir: None
            try:
                note = agent_runner.preclone_workspace({
                    "repo": "acme/demo",
                    "branch": "agent/pr-34",
                    "mode": "self_improve_pr_fix",
                    "submode": "auto_rebase",
                })
                self.assertTrue(captured, "expected git clone command")
                self.assertNotIn("--depth", captured[0])
                self.assertIn("--branch", captured[0])
                self.assertIn("Full git history", note)

                captured.clear()
                agent_runner.preclone_workspace({
                    "repo": "acme/demo",
                    "branch": "agent/pr-34",
                    "mode": "self_improve_pr_fix",
                    "submode": "human_feedback",
                })
                self.assertIn("--depth", captured[0])
            finally:
                agent_runner.WORKSPACE = orig_ws
                agent_runner.subprocess.run = orig_run
                agent_runner.install_pre_push_hook = orig_hook


if __name__ == "__main__":
    unittest.main()

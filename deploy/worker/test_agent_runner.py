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
            "+const age = \"AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQ\"\n"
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


if __name__ == "__main__":
    unittest.main()

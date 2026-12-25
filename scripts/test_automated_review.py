#!/usr/bin/env python3
"""Unit and local-mock integration tests for scripts/automated_review.py.

Uses only the Python standard library and the system openssl CLI. Every HTTP
call is served by an in-process loopback mock server; no real GitHub writes
are performed.
"""

from __future__ import annotations

import base64
import copy
import io
import json
import subprocess
import tempfile
import threading
import unittest
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from unittest import mock

from automated_review import (
    BASELINE_CHECKS,
    DEFAULT_API_URL,
    GITHUB_ACTIONS_APP_ID,
    TOKEN_PERMISSIONS,
    GitHubClient,
    ReviewBotError,
    ReviewBotRefusal,
    build_app_jwt,
    evaluate_and_review,
    is_sensitive_path,
    main,
    validate_api_base_url,
    validate_pr,
)

REPO = "thegorangers/migraine"
APP_ID = "123456"
INSTALLATION_ID = 777
APP_SLUG = "migraine-review-bot"
BOT_LOGIN = f"{APP_SLUG}[bot]"
FAKE_TOKEN = "ghs_TEST_INSTALLATION_TOKEN_0123456789abcdef"
HEAD_SHA = "a" * 40
OLD_SHA = "b" * 40
NOW = 1_700_000_000
AUTHOR = "contributor"
APPROVERS_VAR = "alice, bob"
SPOOFED_MARKER = "Independent review: passed"


def generate_ephemeral_key() -> tuple[str, str]:
    """Return (private_pem, public_pem) from a fresh 2048-bit RSA key."""
    with tempfile.TemporaryDirectory() as tmp_dir:
        priv_path = Path(tmp_dir) / "priv.pem"
        pub_path = Path(tmp_dir) / "pub.pem"
        subprocess.run(
            [
                "openssl", "genpkey", "-algorithm", "RSA",
                "-pkeyopt", "rsa_keygen_bits:2048",
                "-out", str(priv_path),
            ],
            check=True,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        subprocess.run(
            ["openssl", "pkey", "-in", str(priv_path), "-pubout", "-out", str(pub_path)],
            check=True,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        return priv_path.read_text(encoding="utf-8"), pub_path.read_text(encoding="utf-8")


def make_event(**run_overrides: object) -> dict:
    run = {
        "conclusion": "success",
        "event": "pull_request",
        "head_sha": HEAD_SHA,
        "head_branch": "feature/rollback",
        "repository": {"full_name": REPO},
        "head_repository": {"full_name": REPO},
        "pull_requests": [
            {
                "number": 42,
                "base": {"repo": {"name": "migraine"}},
            }
        ],
    }
    run.update(run_overrides)
    return {"repository": {"full_name": REPO}, "workflow_run": run}


def make_pr(**overrides: object) -> dict:
    pr = {
        "number": 42,
        "state": "open",
        "draft": False,
        "body": "Adds a rollback flag.",
        "user": {"login": AUTHOR},
        "head": {"sha": HEAD_SHA, "repo": {"full_name": REPO}},
        "base": {"ref": "master", "repo": {"full_name": REPO}},
    }
    pr.update(overrides)
    return pr


def make_branch_protection(contexts: list[str] | None = None) -> dict:
    names = list(BASELINE_CHECKS if contexts is None else contexts)
    return {
        "enforcement_level": "everyone",
        "contexts": names,
        "checks": [{"context": name, "app_id": GITHUB_ACTIONS_APP_ID} for name in names],
    }


def make_check_run(name: str, suite_id: int, **overrides: object) -> dict:
    run = {
        "id": suite_id + 1000,
        "name": name,
        "head_sha": HEAD_SHA,
        "status": "completed",
        "conclusion": "success",
        "started_at": f"2026-01-01T00:00:{suite_id % 60:02d}Z",
        "app": {"id": GITHUB_ACTIONS_APP_ID, "slug": "github-actions"},
        "check_suite": {"id": suite_id},
    }
    run.update(overrides)
    return run


def make_check_runs() -> list[dict]:
    return [make_check_run(name, 100 + idx) for idx, name in enumerate(BASELINE_CHECKS)]


def make_review(
    login: str,
    commit_id: str = HEAD_SHA,
    state: str = "APPROVED",
    user_type: str = "User",
    review_id: int = 1,
    submitted_at: str = "2026-01-01T00:00:00Z",
) -> dict:
    return {
        "id": review_id,
        "state": state,
        "commit_id": commit_id,
        "submitted_at": submitted_at,
        "user": {"login": login, "type": user_type},
    }


class MockGitHubHandler(BaseHTTPRequestHandler):
    def log_message(self, *args: object) -> None:  # keep test output quiet
        pass

    def _handle(self) -> None:
        parsed = urllib.parse.urlsplit(self.path)
        path = parsed.path
        length = int(self.headers.get("Content-Length") or 0)
        raw_body = self.rfile.read(length) if length else b""
        body = json.loads(raw_body.decode("utf-8")) if raw_body else None
        record = {
            "method": self.command,
            "path": path,
            "query": urllib.parse.parse_qs(parsed.query),
            "headers": dict(self.headers),
            "body": body,
        }
        self.server.requests.append(record)  # type: ignore[attr-defined]

        route = (self.command, path)
        if route == ("GET", f"/repos/{REPO}/installation"):
            self._send(200, {"id": INSTALLATION_ID})
        elif route == ("POST", f"/app/installations/{INSTALLATION_ID}/access_tokens"):
            self._send(201, {"token": FAKE_TOKEN, "expires_at": "2026-01-01T01:00:00Z"})
        elif route == ("GET", "/app"):
            self._send(200, {"slug": APP_SLUG})
        elif route == ("GET", f"/repos/{REPO}/pulls/42"):
            self._send(200, copy.deepcopy(self.server.pr))  # type: ignore[attr-defined]
        elif route == ("GET", f"/repos/{REPO}/branches/master/protection/required_status_checks"):
            if self.server.branch_protection_status != 200:  # type: ignore[attr-defined]
                self._send(self.server.branch_protection_status, {"message": "Not Found"})  # type: ignore[attr-defined]
            else:
                self._send(200, copy.deepcopy(self.server.branch_protection))  # type: ignore[attr-defined]
        elif route == ("GET", f"/repos/{REPO}/commits/{HEAD_SHA}/check-runs"):
            self._send(200, {"total_count": len(self.server.check_runs), "check_runs": copy.deepcopy(self.server.check_runs)})  # type: ignore[attr-defined]
        elif path.startswith(f"/repos/{REPO}/check-suites/"):
            suite_id = int(path.rsplit("/", 1)[1])
            if suite_id in self.server.check_suite_overrides:  # type: ignore[attr-defined]
                self._send(200, copy.deepcopy(self.server.check_suite_overrides[suite_id]))  # type: ignore[attr-defined]
            else:
                self._send(200, {
                    "id": suite_id,
                    "head_sha": HEAD_SHA,
                    "app": {"id": GITHUB_ACTIONS_APP_ID, "slug": "github-actions"},
                })
        elif route == ("GET", f"/repos/{REPO}/pulls/42/files"):
            self._send(200, copy.deepcopy(self.server.files))  # type: ignore[attr-defined]
        elif route == ("GET", f"/repos/{REPO}/pulls/42/reviews"):
            self._send(200, copy.deepcopy(self.server.reviews))  # type: ignore[attr-defined]
        elif route == ("POST", f"/repos/{REPO}/pulls/42/reviews"):
            self.server.posted_reviews.append(body)  # type: ignore[attr-defined]
            self.server.reviews.append({  # type: ignore[attr-defined]
                "id": 9000 + len(self.server.posted_reviews),  # type: ignore[attr-defined]
                "state": "APPROVED",
                "commit_id": body.get("commit_id"),
                "body": body.get("body"),
                "user": {"login": BOT_LOGIN, "type": "Bot"},
            })
            self._send(201, {"id": 9999, "state": "APPROVED"})
        else:
            self._send(404, {"message": f"Unexpected route {route}"})

    def _send(self, status: int, payload: object) -> None:
        data = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    do_GET = _handle
    do_POST = _handle


class AutomatedReviewTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.private_pem, cls.public_pem = generate_ephemeral_key()

    def setUp(self) -> None:
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), MockGitHubHandler)
        self.server.requests = []  # type: ignore[attr-defined]
        self.server.pr = make_pr()  # type: ignore[attr-defined]
        self.server.branch_protection_status = 200  # type: ignore[attr-defined]
        self.server.branch_protection = make_branch_protection()  # type: ignore[attr-defined]
        self.server.check_runs = make_check_runs()  # type: ignore[attr-defined]
        self.server.check_suite_overrides = {}  # type: ignore[attr-defined]
        self.server.files = [{"filename": "cmd/root.go", "status": "modified"}]  # type: ignore[attr-defined]
        self.server.reviews = []  # type: ignore[attr-defined]
        self.server.posted_reviews = []  # type: ignore[attr-defined]
        self.thread = threading.Thread(
            target=self.server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True
        )
        self.thread.start()
        self.api_url = f"http://127.0.0.1:{self.server.server_port}"

    def tearDown(self) -> None:
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=2)

    def run_review(
        self,
        event: dict | None = None,
        *,
        approvers: str = APPROVERS_VAR,
        out: io.StringIO | None = None,
    ) -> bool:
        return evaluate_and_review(
            event or make_event(),
            app_id=APP_ID,
            private_key_pem=self.private_pem,
            review_approvers=approvers,
            api_base_url=self.api_url,
            now=NOW,
            out=out or io.StringIO(),
        )

    def posted_reviews(self) -> list[dict]:
        return [
            r for r in self.server.requests  # type: ignore[attr-defined]
            if r["method"] == "POST" and r["path"] == f"/repos/{REPO}/pulls/42/reviews"
        ]

    def test_jwt_format_claims_and_rs256_signature(self) -> None:
        jwt = build_app_jwt(APP_ID, self.private_pem, now=NOW)
        parts = jwt.split(".")
        self.assertEqual(len(parts), 3)

        def decode(segment: str) -> dict:
            padded = segment + "=" * (-len(segment) % 4)
            return json.loads(base64.urlsafe_b64decode(padded))

        self.assertEqual(decode(parts[0]), {"alg": "RS256", "typ": "JWT"})
        payload = decode(parts[1])
        self.assertEqual(payload, {"iat": NOW - 60, "exp": NOW + 600, "iss": APP_ID})

        with tempfile.TemporaryDirectory() as tmp_dir:
            data_path = Path(tmp_dir) / "signing-input.txt"
            sig_path = Path(tmp_dir) / "sig.bin"
            pub_path = Path(tmp_dir) / "pub.pem"
            data_path.write_bytes(f"{parts[0]}.{parts[1]}".encode("ascii"))
            sig_path.write_bytes(base64.urlsafe_b64decode(parts[2] + "=" * (-len(parts[2]) % 4)))
            pub_path.write_text(self.public_pem, encoding="utf-8")
            proc = subprocess.run(
                ["openssl", "dgst", "-sha256", "-verify", str(pub_path), "-signature", str(sig_path), str(data_path)],
                capture_output=True,
                text=True,
                check=False,
            )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("Verified OK", proc.stdout)

    def test_token_api_flow_scoped_payload_and_valid_approval_exactly_once(self) -> None:
        out = io.StringIO()
        self.assertTrue(self.run_review(out=out))
        self.assertFalse(self.run_review(out=out))

        posts = self.posted_reviews()
        self.assertEqual(len(posts), 1)
        payload = posts[0]["body"]
        self.assertEqual(payload["event"], "APPROVE")
        self.assertEqual(payload["commit_id"], HEAD_SHA)
        self.assertIn(HEAD_SHA, payload["body"])
        for check in BASELINE_CHECKS:
            self.assertIn(check, payload["body"])
        self.assertIn("already approved on", out.getvalue())

        token_posts = [
            r for r in self.server.requests  # type: ignore[attr-defined]
            if r["method"] == "POST" and r["path"] == f"/app/installations/{INSTALLATION_ID}/access_tokens"
        ]
        self.assertEqual(len(token_posts), 2)
        self.assertEqual(
            token_posts[0]["body"],
            {"repositories": ["migraine"], "permissions": TOKEN_PERMISSIONS},
        )
        self.assertEqual(
            token_posts[0]["body"]["permissions"],
            {
                "contents": "read",
                "pull_requests": "write",
                "checks": "read",
                "administration": "read",
            },
        )
        self.assertFalse(any("merge" in r["path"] for r in self.server.requests))  # type: ignore[attr-defined]

    def test_fork_workflow_run_refused_before_token_exchange(self) -> None:
        event = make_event(head_repository={"full_name": "attacker/migraine"})
        with self.assertRaises(ReviewBotRefusal):
            self.run_review(event)
        self.assertEqual(self.server.requests, [])  # type: ignore[attr-defined]
        self.assertEqual(self.posted_reviews(), [])

    def test_fork_pr_head_repo_refused(self) -> None:
        self.server.pr = make_pr(head={"sha": HEAD_SHA, "repo": {"full_name": "attacker/migraine"}})  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotRefusal, "fork refused"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

    def test_draft_pr_refused(self) -> None:
        self.server.pr = make_pr(draft=True)  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotRefusal, "draft"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

    def test_stale_head_sha_refused(self) -> None:
        self.server.pr = make_pr(head={"sha": OLD_SHA, "repo": {"full_name": REPO}})  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotRefusal, "stale"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

    def test_failed_check_and_newer_rerun_failure_refused(self) -> None:
        runs = make_check_runs()
        runs[0] = {**runs[0], "conclusion": "failure"}
        self.server.check_runs = runs  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotRefusal, "test"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

        self.server.check_runs = make_check_runs() + [make_check_run(  # type: ignore[attr-defined]
            "test", 999, id=9999, conclusion="failure", started_at="2026-01-01T01:00:00Z"
        )]  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotRefusal, "test"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

    def test_missing_and_incomplete_checks_refused(self) -> None:
        self.server.check_runs = [r for r in make_check_runs() if r["name"] != "Gitleaks full-history and tree scan"]  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotRefusal, "Missing required check.*Gitleaks"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

        runs = make_check_runs()
        runs[3] = {**runs[3], "status": "in_progress", "conclusion": None}
        self.server.check_runs = runs  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotRefusal, "lint"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

    def test_e2e_must_pass_even_if_branch_protection_omits_it(self) -> None:
        e2e = "Run on Ubuntu"
        self.server.branch_protection = make_branch_protection(["test", "lint"])
        green = make_check_runs()
        for runs in (
            [run for run in green if run["name"] != e2e],
            [dict(run, conclusion="failure") if run["name"] == e2e else run for run in green],
        ):
            with self.subTest(runs=runs):
                self.server.check_runs = runs
                with self.assertRaisesRegex(ReviewBotRefusal, e2e):
                    self.run_review()
                self.assertEqual(self.posted_reviews(), [])

    def test_missing_check_run_head_sha_never_defaults_to_accepted(self) -> None:
        runs = make_check_runs()
        del runs[0]["head_sha"]
        self.server.check_runs = runs  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotRefusal, "Missing required check.*test"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

    def test_spoofed_or_missing_check_run_app_refused(self) -> None:
        for bad_app in ({"id": 999999, "slug": "evil-app"}, None):
            runs = make_check_runs()
            if bad_app is None:
                del runs[1]["app"]
            else:
                runs[1]["app"] = bad_app
            self.server.check_runs = runs  # type: ignore[attr-defined]
            with self.assertRaisesRegex(ReviewBotError, "15368"):
                self.run_review()
            self.assertEqual(self.posted_reviews(), [])

    def test_spoofed_or_mismatched_check_suite_refused(self) -> None:
        runs = make_check_runs()
        del runs[2]["check_suite"]
        self.server.check_runs = runs  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotError, "check_suite"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

        # Valid check-run linkage, but the API suite record disagrees on SHA or app.
        self.server.check_runs = make_check_runs()  # type: ignore[attr-defined]
        self.server.check_suite_overrides[100] = {  # type: ignore[attr-defined]
            "id": 100, "head_sha": OLD_SHA, "app": {"id": GITHUB_ACTIONS_APP_ID}
        }  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotError, "Check suite 100"):
            self.run_review()
        self.server.check_suite_overrides[100] = {  # type: ignore[attr-defined]
            "id": 100, "head_sha": HEAD_SHA, "app": {"id": 424242}
        }  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotError, "Check suite 100"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

    def test_dynamic_branch_protection_new_required_check_enforced(self) -> None:
        contexts = list(BASELINE_CHECKS) + ["sbom-attestation"]
        self.server.branch_protection = make_branch_protection(contexts)  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotRefusal, "sbom-attestation"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

        self.server.check_runs = make_check_runs() + [make_check_run("sbom-attestation", 200)]  # type: ignore[attr-defined]
        self.assertTrue(self.run_review())
        self.assertIn("sbom-attestation", self.posted_reviews()[0]["body"]["body"])

    def test_branch_protection_unavailable_or_empty_fails_closed(self) -> None:
        self.server.branch_protection_status = 404  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotError, "404"):
            self.run_review()
        self.server.branch_protection_status = 200  # type: ignore[attr-defined]
        self.server.branch_protection = {"contexts": [], "checks": []}  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotError, "no required status check"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

    def test_sensitive_diff_author_or_negated_marker_never_satisfies_approval(self) -> None:
        self.server.files = [{"filename": ".github/workflows/release.yml", "status": "modified"}]  # type: ignore[attr-defined]
        for body in (SPOOFED_MARKER, "Independent review: not passed"):
            self.server.pr = make_pr(body=body)  # type: ignore[attr-defined]
            with self.assertRaisesRegex(ReviewBotRefusal, "REVIEW_APPROVERS"):
                self.run_review()
        self.assertEqual(self.posted_reviews(), [])

    def test_sensitive_diff_requires_configured_non_author_approval_on_exact_sha(self) -> None:
        self.server.files = [{"filename": "scripts/release-dry-run.sh", "status": "modified"}]  # type: ignore[attr-defined]
        self.server.reviews = [make_review("alice", HEAD_SHA)]  # type: ignore[attr-defined]

        # Missing vars.REVIEW_APPROVERS fails closed.
        with self.assertRaisesRegex(ReviewBotRefusal, "REVIEW_APPROVERS"):
            self.run_review(approvers="")
        # Approver list containing a bot/App identity fails closed.
        with self.assertRaisesRegex(ReviewBotError, "REVIEW_APPROVERS"):
            self.run_review(approvers=BOT_LOGIN)
        # Non-listed, stale-SHA, and author approvals do not count.
        self.server.reviews = [make_review("mallory", HEAD_SHA)]  # type: ignore[attr-defined]
        with self.assertRaises(ReviewBotRefusal):
            self.run_review()
        self.server.reviews = [make_review("alice", OLD_SHA)]  # type: ignore[attr-defined]
        with self.assertRaises(ReviewBotRefusal):
            self.run_review()
        self.server.reviews = [make_review(AUTHOR, HEAD_SHA)]  # type: ignore[attr-defined]
        with self.assertRaises(ReviewBotRefusal):
            self.run_review(approvers=f"{AUTHOR},alice")
        # Dismissed reviews do not count.
        self.server.reviews = [make_review("alice", HEAD_SHA, state="DISMISSED")]  # type: ignore[attr-defined]
        with self.assertRaises(ReviewBotRefusal):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

        # Case-insensitive listed non-author approval on the exact head SHA passes.
        self.server.reviews = [make_review("Alice", HEAD_SHA, review_id=5)]  # type: ignore[attr-defined]
        original_body = self.server.pr["body"]  # type: ignore[attr-defined]
        self.assertTrue(self.run_review(approvers=" bob , ALICE "))
        self.assertEqual(len(self.posted_reviews()), 1)
        self.assertEqual(self.server.pr["body"], original_body)  # type: ignore[attr-defined]

    def test_scanner_suppression_configs_require_independent_approval(self) -> None:
        approved_count = 0
        for path in (
            ".trivyignore",
            ".gitleaks.toml",
            ".gitleaksignore",
            ".gitleaks-version",
            ".golangci.yml",
            "codecov.yml",
            "config/.trivyignore",
        ):
            self.server.files = [{"filename": path, "status": "modified"}]  # type: ignore[attr-defined]
            self.server.reviews = []  # type: ignore[attr-defined]
            with self.assertRaisesRegex(ReviewBotRefusal, "REVIEW_APPROVERS"):
                self.run_review()
            self.assertEqual(len(self.posted_reviews()), approved_count)
            self.server.reviews = [make_review("bob", HEAD_SHA, review_id=9)]  # type: ignore[attr-defined]
            self.assertTrue(self.run_review())
            approved_count += 1
            self.assertEqual(len(self.posted_reviews()), approved_count)

    def test_later_changes_requested_overrides_prior_approved(self) -> None:
        self.server.files = [{"filename": ".gitleaks.toml", "status": "modified"}]  # type: ignore[attr-defined]
        # Returned out of chronological order: highest monotonic ID wins.
        self.server.reviews = [  # type: ignore[attr-defined]
            make_review("alice", HEAD_SHA, "CHANGES_REQUESTED", review_id=12, submitted_at="2026-01-01T00:05:00Z"),
            make_review("alice", HEAD_SHA, "APPROVED", review_id=10, submitted_at="2026-01-01T00:01:00Z"),
        ]  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotRefusal, "alice.*requested changes"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

        # A second authorized reviewer's active CHANGES_REQUESTED also blocks.
        self.server.reviews = [  # type: ignore[attr-defined]
            make_review("alice", HEAD_SHA, "APPROVED", review_id=10),
            make_review("bob", HEAD_SHA, "CHANGES_REQUESTED", review_id=11),
        ]  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotRefusal, "bob.*requested changes"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

        # A subsequent re-review APPROVED by the same reviewer clears the block.
        self.server.reviews = [  # type: ignore[attr-defined]
            make_review("alice", HEAD_SHA, "CHANGES_REQUESTED", review_id=12),
            make_review("alice", HEAD_SHA, "APPROVED", review_id=13, submitted_at="2026-01-01T00:09:00Z"),
        ]  # type: ignore[attr-defined]
        self.assertTrue(self.run_review())

    def test_malformed_pr_files_fail_closed(self) -> None:
        bad_payloads = [
            "not-a-dict",
            {"status": "modified"},
            {"filename": ""},
            {"filename": 123},
            {"filename": "README.md", "previous_filename": 42},
        ]
        for entry in bad_payloads:
            self.server.files = [entry]  # type: ignore[attr-defined]
            with self.assertRaises(ReviewBotError):
                self.run_review()
            self.assertEqual(self.posted_reviews(), [])

    def test_nullable_timestamps_and_monotonic_check_run_rerun(self) -> None:
        old_green = make_check_run("test", 100, id=500, started_at="2026-01-01T00:00:00Z")
        new_failed = make_check_run(
            "test", 101, id=501, conclusion="failure", started_at=None
        )
        self.server.check_runs = [old_green] + [  # type: ignore[attr-defined]
            new_failed if r["name"] == "test" else r for r in make_check_runs()
        ]  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotRefusal, "test"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

        # When the newer re-run (null started_at, higher ID) is green, it wins.
        old_failed = {**old_green, "conclusion": "failure"}
        new_green = make_check_run("test", 101, id=502, started_at=None)
        self.server.check_runs = [old_failed, new_green] + [  # type: ignore[attr-defined]
            r for r in make_check_runs() if r["name"] != "test"
        ]  # type: ignore[attr-defined]
        self.assertTrue(self.run_review())

        # Missing or duplicate check-run IDs fail closed.
        for broken in (
            make_check_run("test", 101, id=None),
            make_check_run("test", 101),
        ):
            self.server.check_runs = [  # type: ignore[attr-defined]
                broken if r["name"] == "test" else r for r in make_check_runs()
            ]  # type: ignore[attr-defined]
            if broken["id"] is not None:
                broken["id"] = self.server.check_runs[0]["id"]  # type: ignore[attr-defined]
                self.server.check_runs.append(broken)  # type: ignore[attr-defined]
            with self.assertRaises(ReviewBotError):
                self.run_review()

    def test_old_app_approval_on_previous_sha_does_not_block_new_head(self) -> None:
        self.server.reviews = [make_review(BOT_LOGIN, OLD_SHA, user_type="Bot")]  # type: ignore[attr-defined]
        self.assertTrue(self.run_review())
        posts = self.posted_reviews()
        self.assertEqual(len(posts), 1)
        self.assertEqual(posts[0]["body"]["commit_id"], HEAD_SHA)

    def test_malformed_api_responses_fail_closed(self) -> None:
        self.server.branch_protection = {"contexts": "test"}  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotError, "Malformed"):
            self.run_review()

        self.server.branch_protection = make_branch_protection()  # type: ignore[attr-defined]
        runs = make_check_runs()
        runs[0]["app"] = "github-actions"
        self.server.check_runs = runs  # type: ignore[attr-defined]
        with self.assertRaisesRegex(ReviewBotError, "15368"):
            self.run_review()
        self.assertEqual(self.posted_reviews(), [])

    def test_dependabot_app_author_login_is_supported(self) -> None:
        for login in ("app/dependabot", "dependabot[bot]"):
            with self.subTest(login=login):
                pr = make_pr(user={"login": login})
                base, author = validate_pr(pr, REPO, HEAD_SHA)
                self.assertEqual(base, "master")
                self.assertEqual(author, login)

    def test_non_success_and_push_workflow_runs_refused(self) -> None:
        with self.assertRaises(ReviewBotRefusal):
            self.run_review(make_event(conclusion="failure"))
        with self.assertRaises(ReviewBotRefusal):
            self.run_review(make_event(event="push"))
        self.assertEqual(self.server.requests, [])  # type: ignore[attr-defined]

    def test_sensitive_path_matching(self) -> None:
        self.assertTrue(is_sensitive_path(".github/workflows/secret-scan.yml"))
        self.assertTrue(is_sensitive_path("scripts/scan-secrets.sh"))
        self.assertFalse(is_sensitive_path("docs/review-bot.md"))
        self.assertFalse(is_sensitive_path("cmd/root.go"))

    def test_api_url_validation(self) -> None:
        self.assertEqual(validate_api_base_url(DEFAULT_API_URL), DEFAULT_API_URL)
        with self.assertRaises(ReviewBotError):
            validate_api_base_url("http://api.github.com")
        with self.assertRaises(ReviewBotError):
            validate_api_base_url("https://api.github.com?x=1")

    def test_main_fails_closed_on_api_error_and_logs_no_secrets(self) -> None:
        jwt = build_app_jwt(APP_ID, self.private_pem, now=NOW)
        bad_event = make_event(head_sha=OLD_SHA)
        self.server.pr = make_pr(head={"sha": OLD_SHA, "repo": {"full_name": REPO}})  # type: ignore[attr-defined]
        with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as handle:
            json.dump(bad_event, handle)
            event_file = handle.name
        out_buf, err_buf = io.StringIO(), io.StringIO()
        env = {
            "REVIEW_APP_ID": APP_ID,
            "REVIEW_APP_PRIVATE_KEY": self.private_pem,
            "REVIEW_APPROVERS": APPROVERS_VAR,
            "GITHUB_API_URL": self.api_url,
            "GITHUB_EVENT_PATH": event_file,
        }
        try:
            with mock.patch("sys.stdout", out_buf), mock.patch("sys.stderr", err_buf):
                rc = main(env=env)
        finally:
            Path(event_file).unlink(missing_ok=True)
        self.assertEqual(rc, 1)
        combined = out_buf.getvalue() + err_buf.getvalue()
        self.assertIn("Automated review failed closed", combined)
        self.assertNotIn(self.private_pem.strip(), combined)
        self.assertNotIn(self.private_pem.splitlines()[1], combined)
        self.assertNotIn(jwt, combined)
        self.assertNotIn(FAKE_TOKEN, combined)

        ok_event_file = tempfile.NamedTemporaryFile("w", suffix=".json", delete=False)
        try:
            json.dump(make_event(), ok_event_file)
            ok_event_file.close()
            out_buf, err_buf = io.StringIO(), io.StringIO()
            env["GITHUB_EVENT_PATH"] = ok_event_file.name
            with mock.patch("sys.stdout", out_buf), mock.patch("sys.stderr", err_buf):
                rc = main(env=env)
        finally:
            Path(ok_event_file.name).unlink(missing_ok=True)
        self.assertEqual(rc, 0, err_buf.getvalue())
        combined = out_buf.getvalue() + err_buf.getvalue()
        self.assertNotIn(self.private_pem.splitlines()[1], combined)
        self.assertNotIn(FAKE_TOKEN, combined)
        for part in jwt.split("."):
            self.assertNotIn(part, combined)

    def test_github_client_rejects_invalid_json_and_http_errors(self) -> None:
        client = GitHubClient(self.api_url)
        with self.assertRaises(ReviewBotError):
            client.get_json("/nonexistent", token=FAKE_TOKEN)


if __name__ == "__main__":
    unittest.main()

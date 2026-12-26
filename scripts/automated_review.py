#!/usr/bin/env python3
"""Least-privilege GitHub App automated reviewer for Migraine.

Invoked by ``.github/workflows/automated-review.yml`` on ``workflow_run``
(completed) for Tests, Lint, Secret scan, and E2E Tests. The workflow checks out the
default branch only; pull request code is never executed here.

Approves a pull request review only when every gate passes:
  * the workflow_run succeeded on a same-repository pull_request;
  * the PR is open, not a draft, and its head SHA and head repository match
    the workflow_run exactly;
  * every check required by live base-branch protection (plus the known
    baseline) is green on the exact head SHA and was reported by the trusted
    GitHub Actions app (id 15368) with a verified check-suite linkage;
  * if the diff touches release/security-sensitive workflows or scripts, a
    non-author login listed in ``vars.REVIEW_APPROVERS`` has an APPROVED
    review on that exact head SHA;
  * the App actor has not already approved this exact head SHA.

Uses only the Python standard library and the system ``openssl`` CLI.
Never prints the private key, App JWT, or installation token. Never merges.
"""

from __future__ import annotations

import base64
import json
import os
import re
import stat
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Iterable, Mapping
from pathlib import Path
from typing import Any, TextIO

API_VERSION = "2022-11-28"
DEFAULT_API_URL = "https://api.github.com"
GITHUB_ACTIONS_APP_ID = 15368
BASELINE_CHECKS = (
    "test",
    "Run on Ubuntu",  # E2E Tests; preserves the existing protected context.
    "release-verification",
    "lint",
    "security-scan",
    "Gitleaks full-history and tree scan",
)
TOKEN_PERMISSIONS = {
    "contents": "read",
    "pull_requests": "write",
    "checks": "read",
    "administration": "read",
}
SHA_RE = re.compile(r"^[0-9a-f]{40}$")
LOGIN_RE = re.compile(r"^(?:app/)?[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})(?:\[bot\])?$")
MAX_PAGES = 20
PAGE_SIZE = 100

# Changes to CI/release/security definitions require an APPROVED review on
# the exact head SHA from a non-author login in vars.REVIEW_APPROVERS. This
# list is intentionally conservative: workflow or release/signing changes gate.
SENSITIVE_PREFIXES = (
    ".github/workflows/",
    "hack/",
)
SENSITIVE_FILES = frozenset({
    "Makefile",
    ".golangci.yml",
    ".goreleaser.yaml",
    ".trivyignore",
    "Dockerfile",
    "Dockerfile.alpine",
    "codecov.yml",
    "scripts/automated_review.py",
    "scripts/check-candidate-tag.sh",
    "scripts/install-gitleaks.sh",
    "scripts/release-dry-run.sh",
    "scripts/scan-secrets.sh",
    "scripts/test-release-verification.sh",
    "scripts/test-secret-scan.sh",
    "scripts/verify-release-candidate.sh",
})
SCANNER_CONFIG_NAMES = frozenset({
    ".gitleaks-version",
    ".gitleaks.toml",
    ".gitleaksignore",
    ".trivyignore",
})


class ReviewBotError(RuntimeError):
    """Operational or API failure; abort without approving (exit 1)."""


class ReviewBotRefusal(RuntimeError):
    """Expected policy gate not met; abort without approving (exit 0)."""


def _b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


def _compact_json(value: Any) -> bytes:
    return json.dumps(value, separators=(",", ":"), sort_keys=True).encode("utf-8")


def sign_rs256(signing_input: bytes, private_key_pem: str) -> bytes:
    """Sign ``signing_input`` with RS256 via the installed openssl CLI."""
    if not private_key_pem.strip():
        raise ReviewBotError("REVIEW_APP_PRIVATE_KEY is empty")
    try:
        with tempfile.TemporaryDirectory(prefix="review-bot-key-") as tmp_dir:
            os.chmod(tmp_dir, stat.S_IRWXU)
            key_path = Path(tmp_dir) / "app-key.pem"
            fd = os.open(key_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            with os.fdopen(fd, "w", encoding="utf-8") as handle:
                handle.write(private_key_pem)
            proc = subprocess.run(
                ["openssl", "dgst", "-sha256", "-sign", str(key_path)],
                input=signing_input,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                timeout=15,
                check=False,
            )
    except (OSError, subprocess.SubprocessError) as exc:
        raise ReviewBotError(f"Unable to run openssl for JWT signing: {type(exc).__name__}") from None
    if proc.returncode != 0 or not proc.stdout:
        raise ReviewBotError("openssl failed to sign the App JWT; check REVIEW_APP_PRIVATE_KEY format")
    return proc.stdout


def build_app_jwt(app_id: str, private_key_pem: str, now: int | None = None) -> str:
    """Create a short-lived RS256 App JWT (iat=now-60, exp=now+600)."""
    app_id = app_id.strip()
    if not app_id or any(ch.isspace() for ch in app_id):
        raise ReviewBotError("REVIEW_APP_ID must be a non-empty App ID without whitespace")
    issued_at = int(time.time() if now is None else now)
    header = _b64url(_compact_json({"alg": "RS256", "typ": "JWT"}))
    payload = _b64url(_compact_json({"iat": issued_at - 60, "exp": issued_at + 600, "iss": app_id}))
    signing_input = f"{header}.{payload}".encode("ascii")
    signature = _b64url(sign_rs256(signing_input, private_key_pem))
    return f"{signing_input.decode('ascii')}.{signature}"


def validate_api_base_url(url: str) -> str:
    """Allow https anywhere, and plain http only for loopback mock servers."""
    parsed = urllib.parse.urlsplit(url)
    if parsed.scheme not in {"https", "http"} or not parsed.hostname:
        raise ReviewBotError("Invalid GitHub API base URL")
    if parsed.scheme == "http" and parsed.hostname not in {"127.0.0.1", "localhost", "::1"}:
        raise ReviewBotError("Refusing non-loopback plain HTTP GitHub API URL")
    if parsed.query or parsed.fragment:
        raise ReviewBotError("GitHub API base URL must not contain a query or fragment")
    return url.rstrip("/")


def _extract_api_message(raw: bytes) -> str:
    """Return GitHub's short JSON error message without echoing arbitrary bodies."""
    try:
        data = json.loads(raw[:4096].decode("utf-8", errors="replace"))
    except ValueError:
        return ""
    if isinstance(data, dict) and isinstance(data.get("message"), str):
        return data["message"][:160].replace("\n", " ")
    return ""


class GitHubClient:
    """Minimal GitHub REST client that never logs credentials or tokens."""

    def __init__(self, api_base_url: str = DEFAULT_API_URL, timeout: float = 20.0) -> None:
        self.api_base_url = validate_api_base_url(api_base_url)
        self.timeout = timeout

    def request(
        self,
        method: str,
        path: str,
        *,
        token: str | None = None,
        payload: Mapping[str, Any] | None = None,
    ) -> tuple[Any, Mapping[str, str]]:
        if not path.startswith("/"):
            raise ReviewBotError("GitHub API path must start with '/'")
        url = f"{self.api_base_url}{path}"
        headers = {
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": API_VERSION,
            "User-Agent": "migraine-automated-review",
        }
        data: bytes | None = None
        if token:
            headers["Authorization"] = f"Bearer {token}"
        if payload is not None:
            headers["Content-Type"] = "application/json"
            data = _compact_json(payload)
        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                raw = resp.read()
                resp_headers = {k.lower(): v for k, v in resp.headers.items()}
        except urllib.error.HTTPError as exc:
            detail = _extract_api_message(exc.read(8192))
            suffix = f": {detail}" if detail else ""
            raise ReviewBotError(f"GitHub API {method} {path} failed with HTTP {exc.code}{suffix}") from None
        except (urllib.error.URLError, TimeoutError, OSError) as exc:
            raise ReviewBotError(f"GitHub API {method} {path} transport error: {type(exc).__name__}") from None
        if not raw:
            return None, resp_headers
        try:
            return json.loads(raw.decode("utf-8")), resp_headers
        except ValueError:
            raise ReviewBotError(f"GitHub API {method} {path} returned invalid JSON") from None

    def get_json(self, path: str, *, token: str) -> Any:
        data, _ = self.request("GET", path, token=token)
        return data

    def get_paginated(self, path: str, *, token: str, key: str | None = None) -> list[Any]:
        """Fetch all pages; fail closed if the page cap or count check trips."""
        items: list[Any] = []
        parsed = urllib.parse.urlsplit(path)
        params = urllib.parse.parse_qs(parsed.query)
        for page in range(1, MAX_PAGES + 1):
            params["per_page"] = [str(PAGE_SIZE)]
            params["page"] = [str(page)]
            query = urllib.parse.urlencode(params, doseq=True)
            sep = "&" if parsed.query else "?"
            data, headers = self.request("GET", f"{parsed.path}{sep}{query}", token=token)
            if key is not None:
                if not isinstance(data, dict) or not isinstance(data.get(key), list):
                    raise ReviewBotError(f"Unexpected GitHub API response for {parsed.path}")
                if page == 1:
                    total = data.get("total_count")
                    if isinstance(total, int) and total > MAX_PAGES * PAGE_SIZE:
                        raise ReviewBotError(f"Too many results for {parsed.path}; refusing partial scan")
                batch = data[key]
            else:
                if not isinstance(data, list):
                    raise ReviewBotError(f"Unexpected GitHub API response for {parsed.path}")
                batch = data
            items.extend(batch)
            has_next = 'rel="next"' in headers.get("link", "")
            if not has_next and len(batch) < PAGE_SIZE:
                return items
        raise ReviewBotError(f"Pagination limit exceeded for {parsed.path}; refusing partial scan")


def obtain_installation_token(
    client: GitHubClient, repo_full_name: str, jwt: str
) -> tuple[str, str]:
    """Exchange the App JWT for a repository installation token and App slug."""
    installation = client.get_json(f"/repos/{repo_full_name}/installation", token=jwt)
    if not isinstance(installation, dict) or not isinstance(installation.get("id"), int):
        raise ReviewBotError("GitHub App is not installed on this repository")
    installation_id = installation["id"]
    repo_name = repo_full_name.split("/", 1)[1]
    token_data = client.request(
        "POST",
        f"/app/installations/{installation_id}/access_tokens",
        token=jwt,
        payload={
            "repositories": [repo_name],
            "permissions": dict(TOKEN_PERMISSIONS),
        },
    )[0]
    if not isinstance(token_data, dict) or not isinstance(token_data.get("token"), str):
        raise ReviewBotError("Failed to obtain a GitHub App installation token")
    app_data = client.get_json("/app", token=jwt)
    slug = app_data.get("slug") if isinstance(app_data, dict) else None
    if not isinstance(slug, str) or not re.fullmatch(r"[a-z0-9][a-z0-9-]*", slug):
        raise ReviewBotError("Failed to resolve the GitHub App identity")
    return token_data["token"], f"{slug}[bot]"


def is_sensitive_path(filename: str) -> bool:
    basename = filename.rsplit("/", 1)[-1]
    return (
        filename in SENSITIVE_FILES
        or basename in SCANNER_CONFIG_NAMES
        or any(filename.startswith(prefix) for prefix in SENSITIVE_PREFIXES)
    )


def resolve_pr_number(client: GitHubClient, repo_full_name: str, run: Mapping[str, Any], token: str) -> int:
    """Resolve the open PR number for the workflow_run's same-repo head branch."""
    owner = repo_full_name.split("/", 1)[0]
    repo_name = repo_full_name.split("/", 1)[1]
    for entry in run.get("pull_requests") or []:
        if not isinstance(entry, dict) or not isinstance(entry.get("number"), int):
            continue
        # Webhook pull_requests entries may only carry repo id/url/name; the
        # full PR object is fetched and authoritatively checked right after.
        entry_repo = (entry.get("base") or {}).get("repo") or {}
        if entry_repo.get("full_name", repo_full_name) == repo_full_name or entry_repo.get("name") == repo_name:
            return entry["number"]
    head_branch = run.get("head_branch")
    if not isinstance(head_branch, str) or not head_branch:
        raise ReviewBotRefusal("workflow_run has no pull request or head branch")
    query = urllib.parse.urlencode({"head": f"{owner}:{head_branch}", "state": "open"})
    candidates = client.get_json(f"/repos/{repo_full_name}/pulls?{query}", token=token)
    if not isinstance(candidates, list) or not candidates:
        raise ReviewBotRefusal("No open pull request found for workflow_run head branch")
    same_repo = [
        pr for pr in candidates
        if isinstance(pr, dict)
        and ((pr.get("head") or {}).get("repo") or {}).get("full_name") == repo_full_name
    ]
    if len(same_repo) != 1 or not isinstance(same_repo[0].get("number"), int):
        raise ReviewBotRefusal("Could not unambiguously resolve the same-repository pull request")
    return same_repo[0]["number"]


def validate_pr(pr: Mapping[str, Any], repo_full_name: str, head_sha: str) -> tuple[str, str]:
    """Validate PR state/head/base and return (base_branch, author_login)."""
    if pr.get("state") != "open":
        raise ReviewBotRefusal("Pull request is not open")
    if pr.get("draft"):
        raise ReviewBotRefusal("Pull request is a draft")
    head = pr.get("head") or {}
    if head.get("sha") != head_sha:
        raise ReviewBotRefusal("Pull request head SHA is stale relative to workflow_run")
    if (head.get("repo") or {}).get("full_name") != repo_full_name:
        raise ReviewBotRefusal("Pull request head repository is not the current repository (fork refused)")
    base = pr.get("base") or {}
    if (base.get("repo") or {}).get("full_name") != repo_full_name:
        raise ReviewBotRefusal("Pull request base repository mismatch")
    base_branch = base.get("ref")
    if not isinstance(base_branch, str) or not base_branch:
        raise ReviewBotError("Pull request base branch is missing")
    author = (pr.get("user") or {}).get("login")
    if not isinstance(author, str) or not LOGIN_RE.match(author):
        raise ReviewBotError("Pull request author login is missing or malformed")
    return base_branch, author


def fetch_required_checks(
    client: GitHubClient, repo_full_name: str, base_branch: str, token: str
) -> list[str]:
    """Load live required status checks from base-branch protection plus baseline."""
    branch = urllib.parse.quote(base_branch, safe="")
    data = client.get_json(
        f"/repos/{repo_full_name}/branches/{branch}/protection/required_status_checks",
        token=token,
    )
    if not isinstance(data, dict):
        raise ReviewBotError("Unexpected branch protection response")
    contexts: set[str] = set()
    raw_contexts = data.get("contexts")
    if raw_contexts is not None:
        if not isinstance(raw_contexts, list) or any(
            not isinstance(ctx, str) or not ctx for ctx in raw_contexts
        ):
            raise ReviewBotError("Malformed branch protection contexts")
        contexts.update(raw_contexts)
    raw_checks = data.get("checks")
    if raw_checks is not None:
        if not isinstance(raw_checks, list):
            raise ReviewBotError("Malformed branch protection checks")
        for entry in raw_checks:
            if not isinstance(entry, dict) or not isinstance(entry.get("context"), str) or not entry["context"]:
                raise ReviewBotError("Malformed branch protection check entry")
            app_id = entry.get("app_id")
            if app_id is not None and app_id != GITHUB_ACTIONS_APP_ID:
                raise ReviewBotError(
                    f"Branch protection context {entry['context']} is bound to untrusted app {app_id}"
                )
            contexts.add(entry["context"])
    if not contexts:
        raise ReviewBotError("Branch protection has no required status check contexts")
    return sorted(contexts.union(BASELINE_CHECKS))


def check_required_checks(
    client: GitHubClient, repo_full_name: str, head_sha: str, required: Iterable[str], token: str
) -> list[str]:
    """Verify required check-runs on the exact head SHA from GitHub Actions (15368)."""
    check_runs = client.get_paginated(
        f"/repos/{repo_full_name}/commits/{head_sha}/check-runs",
        token=token,
        key="check_runs",
    )
    verified: list[str] = []
    suite_ids: set[int] = set()
    for name in required:
        matching = [
            run for run in check_runs
            if isinstance(run, dict)
            and run.get("name") == name
            and isinstance(run.get("head_sha"), str)
            and run["head_sha"] == head_sha
        ]
        if not matching:
            raise ReviewBotRefusal(f"Missing required check on {head_sha}: {name}")
        # GitHub check-run IDs increase monotonically across re-runs; nullable
        # started_at/created_at must never decide which run is newest.
        run_ids = []
        for run in matching:
            run_id = run.get("id")
            if not isinstance(run_id, int) or isinstance(run_id, bool) or run_id <= 0:
                raise ReviewBotError(f"Check {name} has a missing or invalid id")
            run_ids.append(run_id)
        if len(set(run_ids)) != len(run_ids):
            raise ReviewBotError(f"Check {name} has ambiguous duplicate check-run ids")
        latest = max(matching, key=lambda r: r["id"])
        app = latest.get("app")
        if not isinstance(app, dict) or app.get("id") != GITHUB_ACTIONS_APP_ID:
            raise ReviewBotError(f"Check {name} is missing trusted GitHub Actions app id 15368")
        suite = latest.get("check_suite")
        if (
            not isinstance(suite, dict)
            or not isinstance(suite.get("id"), int)
            or isinstance(suite.get("id"), bool)
            or suite["id"] <= 0
        ):
            raise ReviewBotError(f"Check {name} is missing a valid check_suite linkage")
        if latest.get("status") != "completed" or latest.get("conclusion") != "success":
            state = latest.get("conclusion") or latest.get("status") or "unknown"
            raise ReviewBotRefusal(f"Required check not green: {name} ({state})")
        suite_ids.add(suite["id"])
        verified.append(name)

    for suite_id in sorted(suite_ids):
        suite_data = client.get_json(f"/repos/{repo_full_name}/check-suites/{suite_id}", token=token)
        suite_app = suite_data.get("app") if isinstance(suite_data, dict) else None
        if (
            not isinstance(suite_data, dict)
            or suite_data.get("head_sha") != head_sha
            or not isinstance(suite_app, dict)
            or suite_app.get("id") != GITHUB_ACTIONS_APP_ID
        ):
            raise ReviewBotError(f"Check suite {suite_id} failed head SHA or GitHub Actions app verification")
    return verified


def sensitive_touched_paths(client: GitHubClient, repo_full_name: str, pr_number: int, token: str) -> set[str]:
    files = client.get_paginated(f"/repos/{repo_full_name}/pulls/{pr_number}/files", token=token)
    touched = set()
    for entry in files:
        if not isinstance(entry, dict):
            raise ReviewBotError("Malformed pull request file entry")
        filename = entry.get("filename")
        if not isinstance(filename, str) or not filename or "\x00" in filename:
            raise ReviewBotError("Pull request file entry is missing a valid filename")
        if is_sensitive_path(filename):
            touched.add(filename)
        previous = entry.get("previous_filename")
        if previous is not None:
            if not isinstance(previous, str) or not previous:
                raise ReviewBotError("Pull request file entry has an invalid previous_filename")
            if is_sensitive_path(previous):
                touched.add(previous)
    return touched


def parse_approvers(raw: str, bot_login: str) -> set[str]:
    """Parse comma-separated logins from vars.REVIEW_APPROVERS, excluding the App."""
    approvers = set()
    for part in raw.split(","):
        login = part.strip()
        if not login:
            continue
        if login.lower().endswith("[bot]") or login.lower() == bot_login.lower():
            raise ReviewBotError("REVIEW_APPROVERS must list human GitHub logins, not bot accounts")
        if not LOGIN_RE.match(login):
            raise ReviewBotError(f"Malformed login in REVIEW_APPROVERS: {login!r}")
        approvers.add(login.lower())
    return approvers


def latest_reviews_on_head(reviews: Iterable[Any], head_sha: str) -> dict[str, dict[str, Any]]:
    """Return each reviewer's latest review on head_sha, keyed by lowercase login.

    GitHub review IDs increase monotonically with submission order. Missing or
    duplicate IDs on the current head are rejected as ambiguous.
    """
    latest: dict[str, dict[str, Any]] = {}
    for review in reviews:
        if not isinstance(review, dict):
            raise ReviewBotError("Malformed pull request review entry")
        if review.get("commit_id") != head_sha:
            continue
        user = review.get("user")
        login = user.get("login") if isinstance(user, dict) else None
        if not isinstance(login, str) or not login:
            raise ReviewBotError("Review on current head is missing author login")
        review_id = review.get("id")
        if not isinstance(review_id, int) or isinstance(review_id, bool) or review_id <= 0:
            raise ReviewBotError(f"Review by {login} has a missing or invalid id")
        if not isinstance(review.get("state"), str) or not review["state"]:
            raise ReviewBotError(f"Review by {login} has no state")
        key = login.lower()
        previous = latest.get(key)
        if previous is not None:
            if review_id == previous["id"]:
                raise ReviewBotError(f"Ambiguous duplicate review id {review_id} for {login}")
            if review_id > previous["id"]:
                latest[key] = review
        else:
            latest[key] = review
    return latest


def has_independent_approval(
    reviews: Iterable[Any], head_sha: str, author_login: str, approvers: set[str], bot_login: str
) -> bool:
    """Evaluate each authorized approver's latest review on the exact head SHA.

    A later CHANGES_REQUESTED (from any authorized reviewer) blocks; otherwise
    at least one non-author authorized reviewer's latest review must be APPROVED.
    """
    if not approvers:
        raise ReviewBotRefusal("Sensitive paths changed but vars.REVIEW_APPROVERS has no valid reviewers")
    author_lower = author_login.lower()
    latest = latest_reviews_on_head(reviews, head_sha)
    has_approval = False
    for login_lower in sorted(approvers):
        if login_lower == author_lower or login_lower == bot_login.lower():
            continue
        review = latest.get(login_lower)
        if review is None:
            continue
        if review["state"] == "CHANGES_REQUESTED":
            raise ReviewBotRefusal(
                f"Sensitive release/security paths changed; {login_lower} "
                f"requested changes on {head_sha}"
            )
        if review["state"] == "APPROVED" and review["user"].get("type") != "Bot":
            has_approval = True
    if has_approval:
        return True
    raise ReviewBotRefusal(
        "Sensitive release/security paths changed; requires an APPROVED review "
        f"on {head_sha} from a non-author login in vars.REVIEW_APPROVERS"
    )


def already_approved(reviews: Iterable[Any], bot_login: str, head_sha: str) -> bool:
    for review in reviews:
        if (
            isinstance(review, dict)
            and review.get("state") == "APPROVED"
            and review.get("commit_id") == head_sha
            and isinstance(review.get("user"), dict)
            and review["user"].get("login") == bot_login
        ):
            return True
    return False


def build_approval_body(head_sha: str, verified_checks: Iterable[str]) -> str:
    lines = [
        "Automated least-privilege review passed.",
        "",
        f"Head SHA: `{head_sha}`",
        "",
        "Verified required checks:",
    ]
    lines.extend(f"- `{name}` (completed / success)" for name in verified_checks)
    return "\n".join(lines)


def evaluate_and_review(
    event: Mapping[str, Any],
    *,
    app_id: str,
    private_key_pem: str,
    review_approvers: str = "",
    api_base_url: str = DEFAULT_API_URL,
    now: int | None = None,
    out: TextIO = sys.stdout,
) -> bool:
    """Run the review gates and POST one APPROVE review when eligible.

    Returns True when a new APPROVE review was posted, False when skipped or
    refused. Raises ReviewBotRefusal or ReviewBotError without approving.
    """
    run = event.get("workflow_run")
    if not isinstance(run, dict):
        raise ReviewBotRefusal("Event payload has no workflow_run")
    if run.get("conclusion") != "success":
        raise ReviewBotRefusal("workflow_run conclusion is not success")
    if run.get("event") != "pull_request":
        raise ReviewBotRefusal("workflow_run event is not pull_request")

    repo = event.get("repository") or {}
    repo_full_name = repo.get("full_name")
    if not isinstance(repo_full_name, str) or repo_full_name.count("/") != 1:
        raise ReviewBotError("Invalid repository full_name in event payload")
    if (run.get("repository") or {}).get("full_name") != repo_full_name:
        raise ReviewBotRefusal("workflow_run repository does not match current repository")
    if (run.get("head_repository") or {}).get("full_name") != repo_full_name:
        raise ReviewBotRefusal("workflow_run head repository is a fork; refusing")

    head_sha = run.get("head_sha")
    if not isinstance(head_sha, str) or not SHA_RE.match(head_sha):
        raise ReviewBotError("workflow_run head_sha is not a full 40-character commit SHA")

    client = GitHubClient(api_base_url)
    jwt = build_app_jwt(app_id, private_key_pem, now=now)
    token, bot_login = obtain_installation_token(client, repo_full_name, jwt)
    approvers = parse_approvers(review_approvers, bot_login)

    pr_number = resolve_pr_number(client, repo_full_name, run, token)
    pr = client.get_json(f"/repos/{repo_full_name}/pulls/{pr_number}", token=token)
    if not isinstance(pr, dict):
        raise ReviewBotError("Unexpected pull request response")
    base_branch, author_login = validate_pr(pr, repo_full_name, head_sha)
    required_names = fetch_required_checks(client, repo_full_name, base_branch, token)
    verified_checks = check_required_checks(client, repo_full_name, head_sha, required_names, token)
    touched = sensitive_touched_paths(client, repo_full_name, pr_number, token)
    reviews = client.get_paginated(f"/repos/{repo_full_name}/pulls/{pr_number}/reviews", token=token)

    if touched:
        has_independent_approval(reviews, head_sha, author_login, approvers, bot_login)

    if already_approved(reviews, bot_login, head_sha):
        print(f"PR #{pr_number}: already approved on {head_sha} by {bot_login}; skipping.", file=out)
        return False

    body = build_approval_body(head_sha, verified_checks)
    client.request(
        "POST",
        f"/repos/{repo_full_name}/pulls/{pr_number}/reviews",
        token=token,
        payload={"commit_id": head_sha, "event": "APPROVE", "body": body},
    )
    print(
        f"PR #{pr_number}: approved head {head_sha} after verifying "
        f"{len(verified_checks)} required checks.",
        file=out,
    )
    return True


def _redact(text: str, *secrets: str) -> str:
    for secret in secrets:
        if secret:
            text = text.replace(secret, "[REDACTED]")
    return text


def main(argv: list[str] | None = None, env: Mapping[str, str] | None = None) -> int:
    environ = os.environ if env is None else env
    app_id = environ.get("REVIEW_APP_ID", "")
    private_key = environ.get("REVIEW_APP_PRIVATE_KEY", "")
    api_base_url = environ.get("GITHUB_API_URL", DEFAULT_API_URL)
    event_path = environ.get("GITHUB_EVENT_PATH", "")
    try:
        if not event_path:
            raise ReviewBotError("GITHUB_EVENT_PATH is not set")
        event = json.loads(Path(event_path).read_text(encoding="utf-8"))
        if not isinstance(event, dict):
            raise ReviewBotError("Event payload must be a JSON object")
        evaluate_and_review(
            event,
            app_id=app_id,
            private_key_pem=private_key,
            review_approvers=environ.get("REVIEW_APPROVERS", ""),
            api_base_url=api_base_url,
        )
        return 0
    except ReviewBotRefusal as exc:
        print(_redact(f"Not approving pull request: {exc}", app_id, private_key), file=sys.stderr)
        return 0
    except (ReviewBotError, OSError, ValueError) as exc:
        print(_redact(f"Automated review failed closed: {exc}", app_id, private_key), file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())

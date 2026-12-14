#!/usr/bin/env python3
"""Verify that a booted Keycloak realm serves expected OIDC groups claims.

Keycloak's `start-dev --import-realm` can occasionally finish serving
`/.well-known/openid-configuration` while omitting optional client scope or
group-membership bindings for imported users, which surfaces later as
`no_binding` for `admin@example.com` across every login in that container.

This script reads the realm fixture as the single source of truth, performs a
direct-access token exchange with `scope=openid profile email groups` for every
imported user that declares group memberships, decodes the `id_token` payload,
and verifies `groups` and `email_verified` match the fixture. Raw tokens and
credentials are never printed.
"""

from __future__ import annotations

import argparse
import base64
import json
from pathlib import Path
import sys
import urllib.error
import urllib.parse
import urllib.request


DEFAULT_SCOPE = "openid profile email groups"


def decode_jwt_payload(token: str) -> dict:
    parts = token.split(".")
    if len(parts) != 3 or not parts[1]:
        raise ValueError("id_token is not a three-part JWT")
    segment = parts[1]
    padding = "=" * (-len(segment) % 4)
    try:
        raw = base64.urlsafe_b64decode(segment + padding)
        payload = json.loads(raw.decode("utf-8"))
    except Exception as exc:
        raise ValueError(f"decode id_token payload: {exc}") from exc
    if not isinstance(payload, dict):
        raise ValueError("id_token payload is not a JSON object")
    return payload


def load_fixture_checks(realm_file: Path) -> tuple[str, str, str, list[dict]]:
    data = json.loads(realm_file.read_text(encoding="utf-8"))
    realm = data.get("realm")
    if not isinstance(realm, str) or not realm:
        raise ValueError(f"{realm_file}: missing realm name")
    clients = data.get("clients") or []
    if len(clients) != 1:
        raise ValueError(f"{realm_file}: expected 1 client, found {len(clients)}")
    client = clients[0]
    client_id = client.get("clientId")
    client_secret = client.get("secret")
    if not isinstance(client_id, str) or not client_id:
        raise ValueError(f"{realm_file}: missing clientId")
    if not isinstance(client_secret, str) or not client_secret:
        raise ValueError(f"{realm_file}: missing client secret")

    checks: list[dict] = []
    for user in data.get("users") or []:
        raw_groups = user.get("groups") or []
        if not raw_groups:
            continue
        username = user.get("username")
        password = next(
            (
                cred.get("value")
                for cred in (user.get("credentials") or [])
                if cred.get("type") == "password" and cred.get("value")
            ),
            None,
        )
        if not isinstance(username, str) or not username or not isinstance(password, str):
            raise ValueError(f"{realm_file}: incomplete credentials for grouped user {username!r}")
        expected_groups = sorted(g.lstrip("/") for g in raw_groups)
        checks.append(
            {
                "username": username,
                "password": password,
                "email_verified": bool(user.get("emailVerified", False)),
                "expected_groups": expected_groups,
            }
        )
    if not checks:
        raise ValueError(f"{realm_file}: no users with group memberships found")
    return realm, client_id, client_secret, checks


def request_token_response(
    token_url: str,
    *,
    client_id: str,
    client_secret: str,
    username: str,
    password: str,
    scope: str,
    timeout: float,
) -> dict:
    body = urllib.parse.urlencode(
        {
            "grant_type": "password",
            "client_id": client_id,
            "client_secret": client_secret,
            "username": username,
            "password": password,
            "scope": scope,
        }
    ).encode("utf-8")
    req = urllib.request.Request(
        token_url,
        data=body,
        headers={"Content-Type": "application/x-www-form-urlencoded"},
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
    except urllib.error.HTTPError as exc:
        err_body = exc.read().decode("utf-8", errors="replace")
        summary = f"HTTP {exc.code}"
        try:
            parsed = json.loads(err_body)
            if isinstance(parsed, dict) and parsed.get("error"):
                summary = f"HTTP {exc.code} ({parsed.get('error')}: {parsed.get('error_description', '')})"
        except json.JSONDecodeError:
            pass
        raise RuntimeError(f"token endpoint error for {username}: {summary}") from None
    except urllib.error.URLError as exc:
        raise RuntimeError(f"token endpoint unreachable for {username}: {exc.reason}") from None

    try:
        parsed = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise RuntimeError(f"token endpoint returned invalid JSON for {username}: {exc}") from None
    if not isinstance(parsed, dict):
        raise RuntimeError(f"token endpoint returned non-object JSON for {username}")
    return parsed


def verify_realm(
    base_url: str,
    realm_file: Path,
    *,
    scope: str = DEFAULT_SCOPE,
    timeout: float = 15.0,
) -> list[str]:
    realm, client_id, client_secret, checks = load_fixture_checks(realm_file)
    token_url = f"{base_url.rstrip('/')}/realms/{realm}/protocol/openid-connect/token"
    failures: list[str] = []

    for check in checks:
        username = check["username"]
        try:
            token_resp = request_token_response(
                token_url,
                client_id=client_id,
                client_secret=client_secret,
                username=username,
                password=check["password"],
                scope=scope,
                timeout=timeout,
            )
        except RuntimeError as exc:
            failures.append(str(exc))
            continue

        id_token = token_resp.get("id_token")
        if not isinstance(id_token, str) or not id_token:
            failures.append(
                f"user={username}: token response missing id_token "
                f"(scope={token_resp.get('scope')!r}, keys={sorted(token_resp.keys())})"
            )
            continue

        try:
            claims = decode_jwt_payload(id_token)
        except ValueError as exc:
            failures.append(f"user={username}: {exc}")
            continue

        actual_groups = claims.get("groups")
        expected_groups = check["expected_groups"]
        actual_verified = claims.get("email_verified")
        expected_verified = check["email_verified"]

        groups_ok = (
            isinstance(actual_groups, list)
            and all(isinstance(item, str) for item in actual_groups)
            and sorted(actual_groups) == expected_groups
        )
        verified_ok = actual_verified is expected_verified

        if not groups_ok or not verified_ok:
            failures.append(
                f"user={username}: id_token claim mismatch "
                f"(expected_groups={expected_groups!r}, actual_groups={actual_groups!r}, "
                f"expected_email_verified={expected_verified!r}, actual_email_verified={actual_verified!r}, "
                f"token_scope={token_resp.get('scope')!r}, claim_keys={sorted(claims.keys())})"
            )

    return failures


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", required=True, help="Keycloak base URL (e.g. http://127.0.0.1:8180)")
    parser.add_argument("--realm-file", required=True, type=Path, help="Path to caesium-realm.json")
    parser.add_argument("--scope", default=DEFAULT_SCOPE, help="OIDC scope string to request")
    parser.add_argument("--timeout", type=float, default=15.0, help="Per-request HTTP timeout in seconds")
    args = parser.parse_args(argv)

    failures = verify_realm(args.base_url, args.realm_file, scope=args.scope, timeout=args.timeout)
    if failures:
        for failure in failures:
            print(f"ERROR: Keycloak realm verification failed: {failure}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

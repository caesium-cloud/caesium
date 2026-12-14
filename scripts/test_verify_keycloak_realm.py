"""Unit tests for scripts/verify-keycloak-realm.py."""

from __future__ import annotations

import base64
import contextlib
import http.server
import importlib.util
import io
import json
from pathlib import Path
import threading
import unittest
import urllib.parse


REPO_ROOT = Path(__file__).resolve().parent.parent
SCRIPT_PATH = REPO_ROOT / "scripts" / "verify-keycloak-realm.py"
REALM_FIXTURE = REPO_ROOT / "test" / "testdata" / "keycloak" / "caesium-realm.json"


def load_module():
    spec = importlib.util.spec_from_file_location("verify_keycloak_realm", SCRIPT_PATH)
    module = importlib.util.module_from_spec(spec)
    assert spec.loader is not None
    spec.loader.exec_module(module)
    return module


MOD = load_module()


def make_jwt(claims: dict) -> str:
    header = base64.urlsafe_b64encode(json.dumps({"alg": "RS256"}).encode()).rstrip(b"=").decode()
    payload = base64.urlsafe_b64encode(json.dumps(claims).encode()).rstrip(b"=").decode()
    return f"{header}.{payload}.signature-bytes-do-not-leak"


class FakeOIDCServer:
    def __init__(self, handler_fn):
        self.requests: list[dict] = []

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_POST(inner_self):
                length = int(inner_self.headers.get("Content-Length", "0"))
                raw = inner_self.rfile.read(length).decode("utf-8")
                form = {k: v[0] for k, v in urllib.parse.parse_qs(raw).items()}
                self.requests.append({"path": inner_self.path, "form": form})
                status, body = handler_fn(inner_self.path, form)
                payload = json.dumps(body).encode("utf-8") if isinstance(body, dict) else body.encode("utf-8")
                inner_self.send_response(status)
                inner_self.send_header("Content-Type", "application/json")
                inner_self.send_header("Content-Length", str(len(payload)))
                inner_self.end_headers()
                inner_self.wfile.write(payload)

            def log_message(inner_self, fmt, *args):
                pass

        self._server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.base_url = f"http://127.0.0.1:{self._server.server_port}"
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)

    def __enter__(self):
        self._thread.start()
        return self

    def __exit__(self, exc_type, exc, tb):
        self._server.shutdown()
        self._server.server_close()
        self._thread.join(timeout=5)


class VerifyKeycloakRealmTests(unittest.TestCase):
    def test_loads_repo_realm_fixture_grouped_users(self):
        realm, client_id, client_secret, checks = MOD.load_fixture_checks(REALM_FIXTURE)
        self.assertEqual(realm, "caesium")
        self.assertEqual(client_id, "caesium")
        self.assertTrue(client_secret)
        by_user = {c["username"]: c for c in checks}
        self.assertEqual(
            by_user["admin@example.com"]["expected_groups"],
            ["caesium-admins"],
        )
        self.assertTrue(by_user["admin@example.com"]["email_verified"])
        self.assertEqual(
            by_user["bob@example.com"]["expected_groups"],
            ["marketing-eng"],
        )
        self.assertNotIn("carol@example.com", by_user)

    def test_passes_when_expected_groups_and_email_verified_present(self):
        user_groups = {
            "admin@example.com": ["caesium-admins"],
            "bob@example.com": ["marketing-eng"],
        }

        def respond(path, form):
            self.assertEqual(path, "/realms/caesium/protocol/openid-connect/token")
            self.assertEqual(form["grant_type"], "password")
            self.assertEqual(form["scope"], "openid profile email groups")
            user = form["username"]
            return 200, {
                "access_token": "secret-access-token",
                "id_token": make_jwt(
                    {
                        "sub": f"sub-{user}",
                        "email": user,
                        "email_verified": True,
                        "groups": user_groups[user],
                    }
                ),
                "scope": "openid profile email groups",
            }

        with FakeOIDCServer(respond) as server:
            stdout, stderr = io.StringIO(), io.StringIO()
            with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
                rc = MOD.main(["--base-url", server.base_url, "--realm-file", str(REALM_FIXTURE)])

        self.assertEqual(rc, 0)
        self.assertEqual(stdout.getvalue(), "")
        self.assertEqual(stderr.getvalue(), "")
        self.assertEqual(len(server.requests), 2)

    def test_fails_and_redacts_secrets_when_groups_claim_is_missing(self):
        raw_id_token = make_jwt(
            {
                "sub": "sub-admin",
                "email": "admin@example.com",
                "email_verified": True,
            }
        )

        def respond(path, form):
            if form["username"] == "admin@example.com":
                return 200, {
                    "access_token": "should-never-appear-in-logs",
                    "id_token": raw_id_token,
                    "scope": "openid profile email",
                }
            return 200, {
                "id_token": make_jwt(
                    {
                        "sub": "sub-bob",
                        "email": "bob@example.com",
                        "email_verified": True,
                        "groups": ["marketing-eng"],
                    }
                ),
                "scope": "openid profile email groups",
            }

        with FakeOIDCServer(respond) as server:
            stdout, stderr = io.StringIO(), io.StringIO()
            with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
                rc = MOD.main(["--base-url", server.base_url, "--realm-file", str(REALM_FIXTURE)])

        err = stderr.getvalue()
        self.assertEqual(rc, 1)
        self.assertEqual(stdout.getvalue(), "")
        self.assertIn("user=admin@example.com", err)
        self.assertIn("expected_groups=['caesium-admins']", err)
        self.assertIn("actual_groups=None", err)
        self.assertIn("token_scope='openid profile email'", err)
        # Never leak tokens, passwords, or client secrets.
        self.assertNotIn(raw_id_token, err)
        self.assertNotIn("should-never-appear-in-logs", err)
        self.assertNotIn("signature-bytes-do-not-leak", err)
        self.assertNotIn("kc-lane-admin-password", err)
        self.assertNotIn("caesium-keycloak-lane-client-secret", err)

    def test_fails_when_groups_contains_leading_slash_path(self):
        def respond(path, form):
            groups = ["/caesium-admins"] if form["username"] == "admin@example.com" else ["marketing-eng"]
            return 200, {
                "id_token": make_jwt(
                    {
                        "sub": "sub",
                        "email": form["username"],
                        "email_verified": True,
                        "groups": groups,
                    }
                ),
                "scope": "openid profile email groups",
            }

        with FakeOIDCServer(respond) as server:
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                rc = MOD.main(["--base-url", server.base_url, "--realm-file", str(REALM_FIXTURE)])

        self.assertEqual(rc, 1)
        self.assertIn("actual_groups=['/caesium-admins']", stderr.getvalue())

    def test_fails_cleanly_on_oauth_error_without_leaking_credentials(self):
        def respond(path, form):
            return 401, {"error": "invalid_grant", "error_description": "Invalid user credentials"}

        with FakeOIDCServer(respond) as server:
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                rc = MOD.main(["--base-url", server.base_url, "--realm-file", str(REALM_FIXTURE)])

        err = stderr.getvalue()
        self.assertEqual(rc, 1)
        self.assertIn("HTTP 401 (invalid_grant: Invalid user credentials)", err)
        self.assertNotIn("kc-lane-admin-password", err)
        self.assertNotIn("caesium-keycloak-lane-client-secret", err)


if __name__ == "__main__":
    unittest.main()

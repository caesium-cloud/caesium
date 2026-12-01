#!/usr/bin/env python3
"""The builder installs golangci-lint by retrying the release URL itself."""
import os
from pathlib import Path
import stat
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts" / "install-golangci-lint.sh"
DOCKERFILE = ROOT / "build" / "Dockerfile.build"
VERSION = "v2.13.2"


def write_executable(path, text):
    path.write_text(text)
    path.chmod(path.stat().st_mode | stat.S_IEXEC)


class InstallGolangciLintTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.bindir = self.root / "bin"
        self.calls = self.root / "curl-urls"
        self.sleeps = self.root / "sleeps"
        self.count = self.root / "curl-count"
        self.count.write_text("0")
        self.bin = self.root / "fakes"
        self.bin.mkdir()
        write_executable(self.bin / "curl", """#!/bin/sh
set -eu
dest=
url=
prev=
for arg in "$@"; do
  if [ "$prev" = "-o" ]; then
    dest=$arg
  fi
  prev=$arg
  url=$arg
done
printf '%s\\n' "$url" >> "$CURL_LOG"
n=$(cat "$CURL_COUNT")
n=$((n + 1))
printf '%s\\n' "$n" > "$CURL_COUNT"
if [ "$n" -le "${CURL_FAIL_UNTIL:-0}" ]; then
  echo "curl: HTTP status 618 jwt:expired" >&2
  exit 22
fi
printf '%s' "${CURL_BODY:-archive-bytes}" > "$dest"
""")
        write_executable(self.bin / "sha256sum", """#!/usr/bin/env python3
import hashlib
import os
import sys

if os.environ.get("SHA256_MODE", "verify") == "accept":
    sys.exit(0)
for line in sys.stdin:
    parts = line.split()
    if len(parts) < 2:
        continue
    want, path = parts[0], parts[-1]
    got = hashlib.sha256(open(path, "rb").read()).hexdigest()
    if got != want:
        sys.stderr.write("sha256sum: FAILED\\n")
        sys.exit(1)
    print(path + ": OK")
""")
        write_executable(self.bin / "tar", """#!/bin/sh
set -eu
dest=
prev=
for arg in "$@"; do
  if [ "$prev" = "-C" ]; then
    dest=$arg
  fi
  prev=$arg
done
machine=$(uname -m)
case "$machine" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "fake tar: unsupported $machine" >&2; exit 1 ;;
esac
dir="$dest/golangci-lint-2.13.2-linux-$arch"
mkdir -p "$dir"
cat > "$dir/golangci-lint" <<'EOF'
#!/bin/sh
n=$(cat "$CURL_COUNT")
if [ "$n" -le "${VERSION_FAIL_UNTIL:-0}" ]; then
  echo "golangci-lint: version check failed" >&2
  exit 1
fi
echo "golangci-lint has version 2.13.2"
exit 0
EOF
chmod 0755 "$dir/golangci-lint"
""")
        write_executable(self.bin / "sleep", """#!/bin/sh
printf '%s\\n' "$1" >> "$SLEEP_LOG"
""")

    def run_install(self, attempts="6", fail_until="0", version_fail_until="0", sha_mode="accept", extra_env=None):
        env = os.environ.copy()
        env.update({
            "PATH": str(self.bin) + os.pathsep + env.get("PATH", ""),
            "CURL_LOG": str(self.calls),
            "CURL_COUNT": str(self.count),
            "CURL_FAIL_UNTIL": fail_until,
            "SLEEP_LOG": str(self.sleeps),
            "SHA256_MODE": sha_mode,
            "VERSION_FAIL_UNTIL": version_fail_until,
            "GOLANGCI_LINT_INSTALL_ATTEMPTS": attempts,
        })
        if extra_env:
            env.update(extra_env)
        return subprocess.run(
            ["sh", str(SCRIPT), VERSION, str(self.bindir)],
            env=env, capture_output=True, text=True)

    def urls(self):
        if not self.calls.exists():
            return []
        return [line for line in self.calls.read_text().splitlines() if line]

    def test_retries_expired_release_url_then_installs(self):
        result = self.run_install(fail_until="2")
        self.assertEqual(result.returncode, 0, result.stderr)
        machine = os.uname().machine
        arch = "arm64" if machine in ("arm64", "aarch64") else "amd64"
        url = ("https://github.com/golangci/golangci-lint/releases/download/"
               "v2.13.2/golangci-lint-2.13.2-linux-" + arch + ".tar.gz")
        self.assertEqual(self.urls(), [url, url, url])
        self.assertNotIn("release-assets.githubusercontent.com", "\n".join(self.urls()))
        self.assertEqual(self.sleeps.read_text().splitlines(), ["1", "2"])
        version = subprocess.run([str(self.bindir / "golangci-lint"), "version"],
                                 capture_output=True, text=True, env={**os.environ, "CURL_COUNT": str(self.count)})
        self.assertEqual(version.returncode, 0, version.stderr)
        self.assertIn("2.13.2", version.stdout)

    def test_checksum_mismatch_does_not_install(self):
        result = self.run_install(attempts="3", sha_mode="verify")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertEqual(len(self.urls()), 3)
        self.assertFalse((self.bindir / "golangci-lint").exists())
        self.assertEqual(self.sleeps.read_text().splitlines(), ["1", "2"])
        self.assertIn("install failed after 3 attempts", result.stderr)
        self.assertIn("sha256sum: FAILED", result.stderr)

    def test_version_check_failure_retries(self):
        result = self.run_install(version_fail_until="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(self.urls()), 2)
        self.assertEqual(self.sleeps.read_text().splitlines(), ["1"])

    def test_rejects_a_non_positive_attempt_budget(self):
        for attempts in ("0", "nope"):
            with self.subTest(attempts=attempts):
                self.calls.unlink(missing_ok=True)
                result = self.run_install(attempts=attempts)
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertFalse(self.calls.exists())
                self.assertIn("positive integer", result.stderr)

    def test_dockerfile_retries_from_the_release_page(self):
        text = DOCKERFILE.read_text()
        self.assertIn("COPY scripts/install-golangci-lint.sh", text)
        self.assertIn("sh /tmp/install-golangci-lint.sh v2.13.2", text)
        self.assertNotIn("golangci/golangci-lint/HEAD/install.sh", text)
        self.assertNotIn("golangci/golangci-lint/master/install.sh", text)


if __name__ == "__main__":
    unittest.main()

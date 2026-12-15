"""Exercise the cluster controller's previous-image verifier without Docker."""

import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import unittest


def digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


class PreviousArchiveTest(unittest.TestCase):
    def test_pod_ids_include_only_pinned_and_verified_images(self):
        tag = "caesiumcloud/caesium:v0.1.0"
        platform = {"os": "linux", "architecture": "amd64"}
        config = json.dumps(platform).encode()
        layer = b"previous image layer"

        def descriptor(data):
            return {"digest": digest(data), "size": len(data)}

        manifest = json.dumps({"schemaVersion": 2, "config": descriptor(config),
                               "layers": [descriptor(layer)]}).encode()
        index = json.dumps({"schemaVersion": 2, "manifests": [
            {**descriptor(manifest), "platform": platform}]}).encode()
        blobs = {"blobs/sha256/" + digest(data)[7:]: data for data in (config, layer, manifest)}
        docker = [{"Config": "blobs/sha256/" + digest(config)[7:], "RepoTags": [tag],
                   "Layers": ["blobs/sha256/" + digest(layer)[7:]]}]

        # Execute the same archive validation and ID assignment used before Seed.
        source = Path(__file__).with_name("lifecycle-tests.sh").read_text()
        start = source.index("  # BEGIN previous archive verification")
        end = source.index("  # END previous archive verification", start)
        script = ("set -euo pipefail\ncluster_die() { exit 1; }\n" + source[start:end]
                  + '\nprintf "%s\\n" "$LC_PREV_IDS"\n')
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "cluster-logs").mkdir()
            with tarfile.open(root / "previous-platform.tar", "w") as tar:
                for name, data in {**blobs, "manifest.json": json.dumps(docker).encode(),
                                   "index.json": index}.items():
                    info = tarfile.TarInfo(name)
                    info.size = len(data)
                    tar.addfile(info, io.BytesIO(data))
            repo_id = digest(b"registry index")
            env = dict(os.environ, LC_ART=tmp, LC_PREV=tag, LC_PREV_ID=repo_id,
                       LC_PLATFORM="linux/amd64", LC_PREV_PLATFORM_DIGEST=digest(manifest))
            result = subprocess.run(["bash", "-c", script], env=env, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            # CRI may report import-<date>@<index digest> instead of the config ID.
            self.assertCountEqual(result.stdout.strip().split(","),
                                  [repo_id, digest(manifest), digest(config), digest(index)])
            env["LC_PREV_PLATFORM_DIGEST"] = digest(b"foreign manifest")
            rejected = subprocess.run(["bash", "-c", script], env=env, text=True, capture_output=True)
            self.assertNotEqual(rejected.returncode, 0)
            self.assertEqual(rejected.stdout, "")
            log = root / "cluster-logs/previous-archive-verification.log"
            self.assertIn("archive manifest differs from pinned", log.read_text())

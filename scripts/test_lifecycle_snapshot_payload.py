"""Exercise the F2 host controller's snapshot capture and proof."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

SOURCE = Path(__file__).with_name("lifecycle-tests.sh").read_text()
CAPTURE = SOURCE[SOURCE.index("    lc_snapshot_hashes()"):SOURCE.index("    # Preserve the live state")]
PROOF = SOURCE.split("LC_SNAP_MEASURED=1 || LC_SNAP_MEASURED=0\n", 1)[1].split("\nPY\n", 1)[0]


class SnapshotPayload(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.logs = self.root / "cluster-logs"
        self.logs.mkdir()
        for name in ["leader-before", "leader-after"]:
            self.write(name + ".json", "{}")
        self.write("snapshot-batch-00.json", json.dumps(dict(
            batch=0, acknowledged_total_applies=1400, truncation_proved=True,
            leader_after={}, leader_file_bytes=100, other_survivor="caesium-0")))
        self.write("stopped-member-raft-index.json", '{"last_persisted_index_upper_bound": 100}')
        self.write("stopped-member-before-writes-files.txt", "1-90\nsnapshot-2-80-1")
        self.write("leader-before-snapshot-files.txt", "snapshot-2-80-2")
        for name in ["leader-after-snapshot", "other-after-snapshot", "rejoined-member"]:
            self.write(name + "-files.txt", "130-205\nsnapshot-2-200-10")
        self.write("rejoined-member.log", "")
        for i, stem in enumerate(["leader-before-rejoin", "rejoined-member"]):
            self.write(stem + "-snapshots.sha256", self.row(str(i)))
            self.write(stem + "-snapshots.payload.sha256", self.row("a"))

    def write(self, name, data):
        (self.logs / name).write_text(data)

    @staticmethod
    def row(digit):
        return digit * 64 + "  snapshot-2-200-10\n"

    def proof(self):
        return subprocess.run([sys.executable, "-c", PROOF], capture_output=True, text=True,
                              env=dict(os.environ, LC_ART=str(self.root), LC_SNAP_BATCH="0",
                                       LC_SNAP_FIRST_TRUNCATED="0", LC_SNAP_SOAK_BATCH="0"))

    def test_equal_payload_with_different_frames(self):
        result = self.proof()
        self.assertEqual(result.returncode, 0, result.stderr)
        evidence = json.loads((self.logs / "snapshot-threshold.json").read_text())
        self.assertEqual(evidence["matched_transferred_payloads"], [{"index": 200, "sha256": "a"*64}])
        self.assertNotEqual(evidence["leader_snapshot_hashes"], evidence["rejoined_snapshot_hashes"])

    def test_changed_payload_or_wrong_file_blocks(self):
        for row, reason in [(self.row("b"), "payloads differ"),
                            (self.row("a").replace("-10", "-11"), "incomplete payload")]:
            self.write("rejoined-member-snapshots.payload.sha256", row)
            result = self.proof()
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(reason, result.stderr)

    def test_streamed_frames_and_corruption(self):
        self.assertIsNotNone(shutil.which("lz4"), "snapshot capture tests require the lz4 CLI")
        data = b"Raft snapshot" * 100000
        script = """set -euo pipefail
lc_ns() {
    if [[ $6 == cat ]]; then cat frame; else
        python3 -c 'import hashlib;print(hashlib.sha256(open("frame","rb").read()).hexdigest(),"snapshot-2-200-10")'
    fi
}
""" + CAPTURE + "\nlc_snapshot_hashes member out.sha256"
        for level in ["-1", "-9"]:
            frame = subprocess.check_output(["lz4", level, "-c"], input=data)
            (self.root / "frame").write_bytes(frame)
            subprocess.run(["bash", "-c", script], cwd=self.root, check=True)
            self.assertEqual((self.root / "out.payload.sha256").read_text().split()[0],
                             hashlib.sha256(data).hexdigest())
        (self.root / "frame").write_bytes(frame[:-4])
        result = subprocess.run(["bash", "-c", script], cwd=self.root, capture_output=True)
        self.assertNotEqual(result.returncode, 0)

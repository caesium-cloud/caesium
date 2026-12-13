"""Selector contract checks for integration-hermetic-tests.py."""
from contextlib import redirect_stderr, redirect_stdout
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import unittest
from unittest.mock import patch


SCRIPT = Path(__file__).with_name("integration-hermetic-tests.py")
SPEC = importlib.util.spec_from_file_location("integration_hermetic_tests", SCRIPT)
runner = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(runner)

SHUTDOWN_RESULT_TESTS = {
    "TestGracefulShutdownResultAcceptsSingleExecutionAndFencedRecovery",
    "TestGracefulShutdownResultRefusesIdentityStatusAndFenceDrift",
    "TestGracefulShutdownResultRequiresUniquePairedBoundEffects",
}


class HermeticIntegrationSelectorTests(unittest.TestCase):
    def test_all_original_requirements_and_shutdown_validators_are_selected(self):
        expected = [name for names in runner.TESTS.values() for name in names]
        self.assertEqual(len(expected), 51)
        self.assertEqual(len(set(expected)), 51)
        self.assertEqual(
            {package: len(names) for package, names in runner.TESTS.items()},
            {
                "./test/connectors/fixture": 7,
                "./test/robustness": 13,
                "./test/lifecycle": 9,
                "./test/robustness/cluster": 17,
                "./test/performance": 5,
            },
        )
        self.assertIn("TestCrashPairRequiresStableHistoryAndStorage", runner.TESTS["./test/robustness"])
        self.assertIn("TestSoakWitnessKeepsRegressionAcrossRecovery", runner.TESTS["./test/robustness"])
        self.assertIn("TestOwnerCrashRecoveryReadHistory", runner.TESTS["./test/robustness"])
        self.assertIn(
            "TestCaptureClusterRunTimeoutDiagnosticRetainsLeaseTaskPodAndRawEvidence",
            runner.TESTS["./test/lifecycle"],
        )
        self.assertTrue(SHUTDOWN_RESULT_TESTS <= set(runner.TESTS["./test/robustness"]))
        self.assertEqual(set(runner.TESTS["./test/connectors/fixture"][-4:]), {
            "TestFixtureProxyRecordsSanitizedTerminalReadOutcome",
            "TestFixtureProxyReadDiagnosticsPreserveOutageAndMalformedRequest",
            "TestFixtureProxyQueryRejectionAndUndecodableResponses",
            "TestFixtureReadDiagnosticsIgnoreOtherRPCsAndAbsentDeadline",
        })

        commands = []

        def fake_go_test(command, **kwargs):
            commands.append(command)
            package = command[-1]
            events = [
                json.dumps({"Action": "pass", "Test": name})
                for name in runner.TESTS[package]
            ]
            return subprocess.CompletedProcess(command, 0, "\n".join(events) + "\n", "")

        with patch.object(runner.subprocess, "run", side_effect=fake_go_test), \
                redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
            self.assertEqual(runner.main(), 0)

        self.assertEqual(len(commands), len(runner.TESTS))
        robustness = next(command for command in commands if command[-1] == "./test/robustness")
        self.assertEqual(
            robustness[:7],
            ["go", "test", "-json", "-race", "-count=1", "-tags=integration", "-timeout=3m"],
        )
        selector = robustness[robustness.index("-run") + 1]
        self.assertEqual(selector, "^(" + "|".join(runner.TESTS["./test/robustness"]) + ")$")
        for name in SHUTDOWN_RESULT_TESTS:
            self.assertIn(name, selector)

    def test_missing_shutdown_validator_pass_fails_closed(self):
        missing = "TestGracefulShutdownResultRequiresUniquePairedBoundEffects"
        commands = []

        def fake_go_test(command, **kwargs):
            commands.append(command)
            package = command[-1]
            passed = [name for name in runner.TESTS[package] if name != missing]
            events = [json.dumps({"Action": "pass", "Test": name}) for name in passed]
            return subprocess.CompletedProcess(command, 0, "\n".join(events) + "\n", "")

        stderr = io.StringIO()
        with patch.object(runner.subprocess, "run", side_effect=fake_go_test), \
                redirect_stdout(io.StringIO()), redirect_stderr(stderr):
            self.assertEqual(runner.main(), 1)
        self.assertEqual(len(commands), len(runner.TESTS))
        self.assertIn(missing, stderr.getvalue())

    def test_fixture_failure_does_not_hide_later_failures_or_passes(self):
        for failure in ("missing", "exit", "malformed"):
            with self.subTest(failure=failure):
                commands = []

                def fake_go_test(command, **kwargs):
                    package = command[-1]
                    commands.append(package)
                    names = runner.TESTS[package]
                    if package == "./test/connectors/fixture" and failure == "missing":
                        names = names[1:]
                    if package == "./test/robustness":
                        names = names[1:]
                    output = "\n".join(json.dumps({"Action": "pass", "Test": name}) for name in names)
                    bad = package == "./test/connectors/fixture"
                    if bad and failure == "malformed":
                        output += "\nnot JSON\n[]"
                    return subprocess.CompletedProcess(command, int(bad and failure == "exit"), output, "")

                stderr = io.StringIO()
                stdout = io.StringIO()
                with patch.object(runner.subprocess, "run", side_effect=fake_go_test), \
                        redirect_stdout(stdout), redirect_stderr(stderr):
                    self.assertEqual(runner.main(), 1)
                self.assertEqual(commands, list(runner.TESTS))
                self.assertIn("./test/connectors/fixture:", stderr.getvalue())
                self.assertIn("./test/robustness:", stderr.getvalue())
                self.assertIn("./test/performance: 5 required hermetic regressions passed", stdout.getvalue())

    def test_fixture_missing_or_skipped_named_pass_fails_closed(self):
        for missing in runner.TESTS["./test/connectors/fixture"]:
            with self.subTest(missing=missing):
                events = [json.dumps({"Action": "skip" if name == missing else "pass", "Test": name})
                          for name in runner.TESTS["./test/connectors/fixture"]]
                result = subprocess.CompletedProcess([], 0, "\n".join(events) + "\n", "")
                with patch.object(runner.subprocess, "run", return_value=result), \
                        redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
                    self.assertEqual(runner.main(), 1)



if __name__ == "__main__":
    unittest.main()

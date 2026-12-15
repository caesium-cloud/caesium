#!/usr/bin/env python3
"""Hermetic checks of the actual owned collector functions; no daemon calls."""
import contextlib
import copy
import io
import hashlib
import importlib.util
import json
from pathlib import Path
import subprocess
import sys
import os
import re
import tempfile
import unittest
from types import SimpleNamespace
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
JOURNEY_SHELL = ROOT / 'scripts/coverage-journeys.sh'
spec = importlib.util.spec_from_file_location('collector', ROOT / 'scripts/coverage-journeys.py')
b = importlib.util.module_from_spec(spec)
spec.loader.exec_module(b)
OWNER, IMAGE, INDEX, CONFIG, CID = 'a' * 40, 'sha256:' + 'b' * 64, 'sha256:' + 'c' * 64, 'sha256:' + 'd' * 64, 'e' * 64
RUN, TASK = '11111111-1111-4111-8111-111111111111', '22222222-2222-4222-8222-222222222222'

class FaultChecks(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.tmp = Path(self.temp.name)
        sleeper = patch.object(b.time, "sleep", return_value=None)
        sleeper.start()
        self.addCleanup(sleeper.stop)

    def pair(self, name):
        path = self.tmp / name
        path.mkdir()
        (path / 'covmeta.actual').write_bytes(b'actual metadata')
        (path / 'covcounters.actual').write_bytes(b'actual counter bytes')
        return path

    def test_manifest_writer_failure_propagates_under_or_list_caller(self):
        fake_bin = self.tmp / 'bin'
        fake_bin.mkdir()
        fake_python = fake_bin / 'python3'
        fake_python.write_text('#!/bin/sh\nexit 37\n')
        fake_python.chmod(0o755)
        script = r'''set +e
source "$1"
coverage_journey_fail() { return 1; }
coverage_journey_write_manifest_required "$2/manifest.json" "$2" || exit 23
exit 91
'''
        env = os.environ.copy()
        env['PATH'] = str(fake_bin) + os.pathsep + env.get('PATH', '')
        result = subprocess.run(['bash', '-c', script, 'manifest-failure', str(JOURNEY_SHELL), str(self.tmp)],
                                capture_output=True, text=True, env=env, timeout=10)
        self.assertEqual(result.returncode, 23, result.stderr)

    def test_backend_consumer_requires_actual_complete_gate_receipt(self):
        valid = {
            'complete': True, 'selected_complete': True,
            'gate_mode': True, 'coverage_contribution': True,
        }
        self.assertTrue(b.complete_backend_gate(valid))
        for key in valid:
            with self.subTest(key=key):
                self.assertFalse(b.complete_backend_gate(dict(valid, **{key: False})))
        self.assertFalse(b.complete_backend_gate(None))
        self.assertFalse(b.complete_backend_gate([]))

    def test_sso_entrypoint_separates_refusal_from_sanitized_unexpected_traceback(self):
        argv = [
            'coverage-journeys.py', 'sso', '--root', str(ROOT),
            '--artifacts', str(self.tmp / 'artifacts'), '--raw', str(self.tmp / 'raw'),
            '--coverage-image', IMAGE, '--builder-image', IMAGE, '--platform', 'linux/amd64',
            '--candidate-sha', OWNER, '--run-id', 'owned', '--build-context', '{}',
            '--image-provenance', 'built-by-this-run', '--docker-socket', '/owned/socket',
            '--socket-gid', '0', '--backend-inputs', '/owned/inputs',
            '--backend-inputs-sha256', 'c' * 64, '--verified', 'true',
        ]

        class FakeCollector:
            failure = None
            def __init__(self, args):
                self.args = args
            def execute(self):
                raise self.failure
            def cleanup(self):
                pass

        with patch.object(b.sys, 'argv', argv), patch.object(b, 'Collector', FakeCollector), \
             patch.object(b.signal, 'signal'):
            FakeCollector.failure = b.JourneyError('SECRET_REFUSAL')
            with patch.object(b.sys, 'stderr', new=io.StringIO()) as refusal_stderr:
                self.assertEqual(b.main(), 1)
            refusal_lines = refusal_stderr.getvalue().splitlines()
            self.assertEqual(len(refusal_lines), 2)
            self.assertEqual(refusal_lines[0],
                             'SSO live coverage journey refused: JourneyError; raw diagnostics withheld')
            refusal = json.loads(refusal_lines[1])
            self.assertEqual(refusal['error'], 'sso-journey-refused')
            self.assertTrue(refusal['exception_type'].endswith('.JourneyError'))
            self.assertEqual(refusal['traceback'][-1]['function'], 'execute')
            self.assertNotIn('SECRET', refusal_stderr.getvalue())

            FakeCollector.failure = RuntimeError('SECRET_UNEXPECTED')
            with patch.object(b.sys, 'stderr', new=io.StringIO()) as unexpected_stderr:
                self.assertEqual(b.main(), 1)
            diagnostic = json.loads(unexpected_stderr.getvalue())
            self.assertEqual(diagnostic['error'], 'unexpected-sso-journey-exception')
            self.assertEqual(diagnostic['exception_type'], 'builtins.RuntimeError')
            self.assertEqual(diagnostic['traceback'][-1]['function'], 'execute')
            self.assertNotIn('SECRET', unexpected_stderr.getvalue())

    def test_configurable_lane_minimums_cannot_weaken_hard_floors(self):
        script = r'''set -e
source "$1"
unset CAESIUM_DISTRIBUTED_INTEGRATION_MIN_PASS CAESIUM_OWNER_MEMORY_INTEGRATION_MIN_PASS
[[ "$(coverage_journey_minimum_passes CAESIUM_DISTRIBUTED_INTEGRATION_MIN_PASS 20)" == 20 ]]
[[ "$(CAESIUM_DISTRIBUTED_INTEGRATION_MIN_PASS=1 coverage_journey_minimum_passes CAESIUM_DISTRIBUTED_INTEGRATION_MIN_PASS 20)" == 20 ]]
[[ "$(CAESIUM_DISTRIBUTED_INTEGRATION_MIN_PASS=00027 coverage_journey_minimum_passes CAESIUM_DISTRIBUTED_INTEGRATION_MIN_PASS 20)" == 27 ]]
[[ "$(CAESIUM_OWNER_MEMORY_INTEGRATION_MIN_PASS=2 coverage_journey_minimum_passes CAESIUM_OWNER_MEMORY_INTEGRATION_MIN_PASS 14)" == 14 ]]
if CAESIUM_OWNER_MEMORY_INTEGRATION_MIN_PASS=2x coverage_journey_minimum_passes CAESIUM_OWNER_MEMORY_INTEGRATION_MIN_PASS 14; then exit 71; fi
if CAESIUM_OWNER_MEMORY_INTEGRATION_MIN_PASS=9999999999 coverage_journey_minimum_passes CAESIUM_OWNER_MEMORY_INTEGRATION_MIN_PASS 14; then exit 72; fi
'''
        result = subprocess.run(['bash', '-c', script, 'minimum-floors', str(JOURNEY_SHELL)],
                                capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_parallel_lanes_overlap_join_fail_closed_and_preserve_parent_cleanup_ids(self):
        script = r'''set -euo pipefail
source "$1"
RAW="$2/raw"
ARTIFACTS="$2/artifacts"
AUDIT="$2/audit"
EVENTS="$2/events"
DONE="$2/done"
CLEANUP_CALLS="$2/cleanup-calls"
ID=run
CANDIDATE_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
IMAGE_ID=sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
mkdir -p "$RAW/journeys" "$ARTIFACTS/journeys" "$AUDIT" "$DONE"
coverage_journey_log_redacted() { cat; }
coverage_journey_fail() { return 1; }
cleanup_coverage_journeys() { return 0; }
coverage_journey_resource() { printf '%s\n' "$*" >>"$CLEANUP_CALLS"; }
parallel_lane() {
  local lane="$1" peer="$2" result="$3" identity
  case "$lane" in
    local) identity=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa ;;
    auth) identity=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb ;;
    distributed) identity=cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc ;;
    owner-memory) identity=dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd ;;
  esac
  coverage_journey_track_pending_name "test-$lane"
  coverage_journey_track_id "$identity"
  printf '%s\n' "$lane" >>"$EVENTS"
  for _ in $(seq 1 200); do
    grep -Fxq "$peer" "$EVENTS" && break
    sleep 0.01
  done
  if ! grep -Fxq "$peer" "$EVENTS"; then touch "$DONE/$lane"; return 41; fi
  mkdir -p "$RAW/journeys/$lane/cli" "$RAW/journeys/$lane/server"
  python3 - "$RAW/journeys/$lane/provenance.json" "$lane" "$CANDIDATE_SHA" "$IMAGE_ID" <<'PY'
import json, pathlib, sys
path, lane, candidate, image = sys.argv[1:]
pathlib.Path(path).write_text(json.dumps({
  'source':'integration-journey', 'lane':lane, 'complete':True,
  'candidate_sha':candidate, 'image_id':image,
  'raw':{'cli':'cli', 'server':'server'}}))
PY
  touch "$DONE/$lane"
  [[ "$result" == pass ]]
}
lane_local=(parallel_lane local auth pass)
lane_auth=(parallel_lane auth local pass)
coverage_journey_run_parallel_pair local-auth local ${#lane_local[@]} "${lane_local[@]}" auth ${#lane_auth[@]} "${lane_auth[@]}"
lane_distributed=(parallel_lane distributed owner-memory fail)
lane_owner=(parallel_lane owner-memory distributed pass)
if coverage_journey_run_parallel_pair distributed-owner distributed ${#lane_distributed[@]} "${lane_distributed[@]}" owner-memory ${#lane_owner[@]} "${lane_owner[@]}"; then
  exit 81
else
  failure_rc=$?
fi
coverage_journey_cleanup_parallel_resources
printf 'FAIL_RC=%s\nNAMES=%s\nCLEANUP_CALLS=%s\n' \
  "$failure_rc" "${COVERAGE_JOURNEY_NAMES[*]}" "$(wc -l <"$CLEANUP_CALLS" | awk '{print $1}')"
'''
        result = subprocess.run(
            ['bash', '-c', script, 'parallel-lanes', str(JOURNEY_SHELL), str(self.tmp)],
            capture_output=True, text=True, timeout=20,
        )
        self.assertEqual(result.returncode, 0, result.stderr + result.stdout)
        self.assertIn('FAIL_RC=1', result.stdout)
        self.assertIn('NAMES=local auth', result.stdout)
        self.assertIn('CLEANUP_CALLS=8', result.stdout)
        self.assertEqual({path.name for path in (self.tmp / 'done').iterdir()},
                         {'local', 'auth', 'distributed', 'owner-memory'})
        self.assertEqual((self.tmp / 'audit/parallel-lane-container-ids.txt').read_text().count('\n'), 4)
        self.assertEqual((self.tmp / 'audit/parallel-lane-container-names.txt').read_text().count('\n'), 4)

    def test_parallel_cancel_retries_delayed_runner_creation_before_join_and_cleans_worker_secret(self):
        fake_bin = self.tmp / 'bin'
        fake_bin.mkdir()
        fake_cli = fake_bin / 'fake_runner'
        fake_cli.write_text('#!/bin/sh\nprintf started >"$FAKE_RUNNER_LAUNCH_FILE"\nsleep 0.25\nprintf "%s\\n" "$$" >"$FAKE_RUNNER_PID_FILE"\nexec sleep 30\n')
        fake_cli.chmod(0o755)
        script = r'''set -euo pipefail
trap 'echo "parallel cancel shell failed at line $LINENO (rc=$?)" >&2' ERR
source "$1"
ID="$(printf 'a%.0s' {1..40})"
CANDIDATE_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
IMAGE_ID=sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
BUILDER_RUN_IMAGE=sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
full_runner_name="$ID-journey-runner-owner-memory"
AUDIT="$2/audit"
ARTIFACTS="$2/artifacts"
SECRET="$2/worker-secret"
CALLS="$2/removal-calls"
mkdir -p "$AUDIT" "$ARTIFACTS"
coverage_journey_enable_parallel_resource_tracking
coverage_journey_resource() {
  local action="$1" kind="$2" name="$3" image="$4"
  printf '%s\t%s\t%s\t%s\n' "$action" "$kind" "$name" "$image" >>"$CALLS"
  [[ "$action $kind $name" == "remove container $ID-journey-runner-owner-memory" ]] || return 0
  local pid
  [[ -s "$FAKE_RUNNER_PID_FILE" ]] || return 0
  pid="$(cat "$FAKE_RUNNER_PID_FILE")"
  kill -TERM "$pid" 2>/dev/null || true
}
blocked_lane() {
  local runner_name="$ID-journey-runner-owner-memory"
  coverage_journey_track_pending_name "$runner_name" "$BUILDER_RUN_IMAGE"
  COVERAGE_JOURNEY_SECRET_FILES+=("$SECRET")
  printf secret >"$SECRET"
  fake_runner run --name "$runner_name"
}
coverage_journey_run_parallel_worker blocked_lane >"$2/worker.log" 2>&1 &
worker=$!
COVERAGE_JOURNEY_WORKER_PIDS+=("$worker")
for _ in $(seq 1 200); do
  [[ -s "$FAKE_RUNNER_LAUNCH_FILE" ]] && break
  sleep 0.01
done
[[ -s "$FAKE_RUNNER_LAUNCH_FILE" ]]
if coverage_journey_cancel_parallel_workers; then exit 71; else cancel_rc=$?; fi
[[ "$cancel_rc" -eq 1 ]]
[[ ! -e "$SECRET" ]]
[[ "${#COVERAGE_JOURNEY_WORKER_PIDS[@]}" -eq 0 ]]
grep -F "$full_runner_name" "$CALLS" >/dev/null
grep -F "$BUILDER_RUN_IMAGE" "$CALLS" >/dev/null
attempts="$(awk -F '\t' -v name="$full_runner_name" '$1 == "remove" && $2 == "container" && $3 == name { n++ } END { print n + 0 }' "$CALLS")"
printf 'runner_name_length=%s\nremoval_attempts=%s\n' "${#full_runner_name}" "$attempts"
'''
        env = os.environ.copy()
        env['PATH'] = str(fake_bin) + os.pathsep + env.get('PATH', '')
        env['FAKE_RUNNER_PID_FILE'] = str(self.tmp / 'fake-runner.pid')
        env['FAKE_RUNNER_LAUNCH_FILE'] = str(self.tmp / 'fake-runner-launching')
        import time
        started = time.monotonic()
        result = subprocess.run(
            ['bash', '-c', script, 'parallel-cancel', str(JOURNEY_SHELL), str(self.tmp)],
            capture_output=True, text=True, env=env, timeout=5,
        )
        elapsed = time.monotonic() - started
        self.assertEqual(result.returncode, 0, result.stderr + result.stdout + (self.tmp / 'worker.log').read_text() + (self.tmp / 'removal-calls').read_text())
        self.assertLess(elapsed, 2.0, f'foreground runner cancellation took {elapsed:.3f}s')
        self.assertIn('runner_name_length=68', result.stdout)
        attempts = int(re.search(r'removal_attempts=(\d+)', result.stdout).group(1))
        self.assertGreaterEqual(attempts, 2, result.stdout)

    def collector(self):
        args = SimpleNamespace(root=str(ROOT), artifacts=str(self.tmp), raw=str(self.tmp / 'raw'),
          coverage_image=IMAGE, builder_image=IMAGE, platform='linux/arm64', candidate_sha=OWNER,
          run_id='owned', build_context='{}', image_provenance='built-by-this-run', verified='true',
          container_cli='docker', docker_socket='/owned/socket', socket_gid=0,
          backend_inputs=str(self.tmp / 'input.json'), backend_inputs_sha256='')
        return b.Collector(args)

    def info(self):
        return {'Id': CID, 'Name': '/owned', 'Image': IMAGE, 'RestartCount': 0,
          'Config': {'Labels': {b.LABEL_OWNER: OWNER, b.LABEL_RUN: 'owned', b.LABEL_LANE: 'lane'}},
          'State': {'Running': False, 'ExitCode': 0, 'OOMKilled': False}}

    def test_sso_fixture_mode_is_set_in_builder_and_host_refuses_unexecutable_output(self):
        # The mocked builder deliberately does not produce an accepted helper;
        # this control only proves that the host no longer chmods its output
        # and that non-executable/symlink outputs remain ineligible.
        for output_kind in ('non-executable', 'symlink'):
            with self.subTest(output_kind=output_kind):
                c = self.collector()
                c.fixture_dir = self.tmp / ('fixture-' + output_kind)
                c.binary_path = c.fixture_dir / 'sso-idp'
                calls = []
                original_chmod = Path.chmod
                host_binary_chmods = []

                def docker_run(*args, check=True, **kwargs):
                    calls.append(args)
                    if args[:2] == ('container', 'inspect'):
                        name = args[2]
                        return subprocess.CompletedProcess(
                            args, 1, '', 'Error: No such container: ' + name)
                    if args[0] == 'run':
                        if output_kind == 'symlink':
                            target = c.fixture_dir / 'target'
                            target.write_bytes(b'not-a-compiled-fixture')
                            original_chmod(target, 0o755)
                            c.binary_path.symlink_to(target.name)
                        else:
                            c.binary_path.write_bytes(b'not-a-compiled-fixture')
                        return subprocess.CompletedProcess(args, 0, '', '')
                    self.fail('unexpected fixture builder operation ' + repr(args))

                def deny_host_binary_chmod(path, mode, **kwargs):
                    if path == c.binary_path:
                        host_binary_chmods.append(mode)
                        raise PermissionError('simulated builder-owned output')
                    return original_chmod(path, mode, **kwargs)

                c.docker_run = docker_run
                with patch.object(Path, 'chmod', deny_host_binary_chmod):
                    with self.assertRaises(b.JourneyError):
                        c.build_fixture()

                self.assertEqual(host_binary_chmods, [])
                builder_args = next(args for args in calls if args[0] == 'run')
                script = builder_args[builder_args.index('-c') + 1]
                self.assertIn('go build -tags=integration -o /fixture/sso-idp ./test/fixtures/sso-idp', script)
                self.assertIn('chmod 0755 /fixture/sso-idp; test -x /fixture/sso-idp', script)
                self.assertEqual(builder_args[-4:-1], (IMAGE, 'sh', '-c'))
                self.assertIn('--pull=never', builder_args)
                self.assertIn('--platform', builder_args)
                self.assertEqual(builder_args[builder_args.index('--platform') + 1], c.platform)

    def command(self, info=None, fault=None):
        state = {'removed': False, 'mutations': []}
        info = info or self.info()
        def run(*args, check=True, **kwargs):
            rc, stdout, stderr = 0, '', ''
            if args[1] == 'inspect':
                if fault == 'socket': rc, stderr = 1, 'Cannot connect to daemon'
                elif state['removed']: rc, stderr = 1, 'Error: No such container: ' + str(args[2])
                else: stdout = json.dumps([info])
            else:
                state['mutations'].append(args)
                if args[1] == 'rm':
                    if fault == 'rm': rc = 1
                    else: state['removed'] = True
                if args[1] == 'kill' and fault == 'flush': rc = 1
            result = subprocess.CompletedProcess(args, rc, stdout, stderr)
            if check and rc: raise b.JourneyError('injected command failure')
            return result
        return run, state

    def test_typed_absence_rejects_socket_foreign_and_present_inventory(self):
        for stderr in ('Cannot connect to daemon', 'Error: No such container: foreign', 'Error: No such container: owned\nextra'):
            self.assertFalse(b.missing_object(subprocess.CompletedProcess([], 1, '', stderr), 'container', 'owned'))
        self.assertFalse(b.missing_object(subprocess.CompletedProcess([], 1, '[{}]', 'Error: No such container: owned'), 'container', 'owned'))
        self.assertTrue(b.missing_object(subprocess.CompletedProcess([], 1, '', 'Error: No such container: owned'), 'container', 'owned'))

    def test_owned_sso_bridge_supports_loopback_publication_and_keeps_identity_checks(self):
        c = self.collector()
        network_id = 'f' * 64
        calls = []

        def daemon(*args, check=True, **kwargs):
            calls.append(args)
            if args == ('network', 'inspect', c.network_name):
                return subprocess.CompletedProcess(args, 1, '',
                    'Error response from daemon: network ' + c.network_name + ' not found')
            if args[:2] == ('network', 'create'):
                # Docker's internal-only bridge drops host publications. Model
                # that protocol distinction, rather than accepting any create.
                daemon.published = '--internal' not in args
                return subprocess.CompletedProcess(args, 0, network_id, '')
            if args == ('network', 'inspect', network_id):
                return subprocess.CompletedProcess(args, 0, json.dumps([{
                    'Id': network_id, 'Labels': {b.LABEL_OWNER: OWNER, b.LABEL_RUN: c.run_id}}]), '')
            if args == ('port', CID, '8080/tcp'):
                if not daemon.published:
                    raise b.JourneyError('container command failed (1): port')
                return subprocess.CompletedProcess(args, 0, '127.0.0.1:49152\n', '')
            self.fail('unexpected daemon operation: ' + repr(args))

        c.docker_run = daemon
        c.create_network()
        self.assertEqual(c.network_id, network_id)
        self.assertEqual(c.host_api_base(CID), 'http://127.0.0.1:49152')
        create = next(args for args in calls if args[:2] == ('network', 'create'))
        self.assertIn(b.LABEL_OWNER + '=' + OWNER, create)
        self.assertIn(b.LABEL_RUN + '=' + c.run_id, create)
        self.assertEqual(create[-1], c.network_name)

        for field, invalid in (('Id', 'foreign'), ('Labels', {b.LABEL_OWNER: 'foreign', b.LABEL_RUN: c.run_id})):
            c = self.collector()
            valid = {'Id': network_id, 'Labels': {b.LABEL_OWNER: OWNER, b.LABEL_RUN: c.run_id}}
            valid[field] = invalid
            c.docker_run = lambda *args, **kwargs: subprocess.CompletedProcess(args, 1, '',
                'Error response from daemon: network ' + c.network_name + ' not found')
            c.docker_stdout = lambda *args: network_id if args[:2] == ('network', 'create') else json.dumps([valid])
            with self.assertRaises(b.JourneyError):
                c.create_network()

    def test_host_api_port_refuses_absence_wildcard_multiple_and_command_failure(self):
        c = self.collector()
        for mapping in ('', '0.0.0.0:49152', '[::]:49152', '127.0.0.1:49152\n127.0.0.1:49153'):
            with self.subTest(mapping=mapping):
                c.docker_stdout = lambda *args: mapping
                with self.assertRaises(b.JourneyError):
                    c.host_api_base(CID)
        with patch.object(c, 'docker_stdout', side_effect=b.JourneyError('container command failed (1): port')):
            with self.assertRaises(b.JourneyError):
                c.host_api_base(CID)

    def test_socket_inventory_failure_cannot_remove_or_prove_absence(self):
        for action in ('absent', 'remove'):
            command, state = self.command(fault='socket')
            with self.assertRaises(b.JourneyError): b.guarded_resource(command, 'container', CID, action, OWNER, 'owned', image=IMAGE)
            self.assertEqual(state['mutations'], [])

    def test_foreign_labels_and_wrong_image_refuse_before_mutation(self):
        for bad in ('owner', 'image'):
            info = self.info()
            if bad == 'owner': info['Config']['Labels'][b.LABEL_OWNER] = 'foreign'
            else: info['Image'] = INDEX
            command, state = self.command(info)
            with self.assertRaises(b.JourneyError): b.guarded_resource(command, 'container', CID, 'remove', OWNER, 'owned', image=IMAGE)
            self.assertEqual(state['mutations'], [])

    def test_failed_rm_and_flush_with_valid_counters_cannot_be_eligible(self):
        self.assertTrue(b.raw_files(self.pair('raw')))
        for fault, action in (('rm', 'remove'), ('flush', 'stop')):
            command, state = self.command(fault=fault)
            with self.assertRaises(b.JourneyError): b.guarded_resource(command, 'container', CID, action, OWNER, 'owned', image=IMAGE)
            self.assertTrue(state['mutations'])

    def test_stop_refuses_signal_exit_restart_oom_and_running_states(self):
        for key, value in (('ExitCode', 143), ('Running', True), ('OOMKilled', True), ('RestartCount', 1)):
            info = self.info()
            if key == 'RestartCount': info[key] = value
            else: info['State'][key] = value
            command, state = self.command(info)
            with self.assertRaises(b.JourneyError): b.guarded_resource(command, 'container', CID, 'stop', OWNER, 'owned', image=IMAGE)
            self.assertEqual(state['mutations'], [
                ('container', 'kill', '--signal=SIGUSR2', CID),
                ('container', 'stop', '-t', '60', CID),
            ])
        command, _ = self.command()
        result = b.guarded_resource(command, 'container', CID, 'stop', OWNER, 'owned', image=IMAGE)
        self.assertEqual(result['flush_rc'], 0)

    def connector_fixture(self, health, fault=None):
        audit = self.tmp / ("audit-" + str(len(list(self.tmp.iterdir()))))
        audit.mkdir()
        info = self.info()
        info["Config"].update(Env=["TOKEN=never-persist-env"])
        info["Config"]["Labels"][b.LABEL_LANE] = "base-connectors"
        info["State"].update(Running=fault != "stopped", Error="never-persist-native-error", StartedAt="2026-10-05T12:00:00Z")
        calls, polls = [], []
        logs = json.dumps({"msg": "connector config loaded", "fingerprint": "a" * 64, "level": "info", "ts": "2026-10-05T12:00:00Z",
                           "error": "csk_neverpersist", "token": "never-persist-token"}) + "\n" + json.dumps(
               {"msg": "Bearer never-persist-bearer", "jwt": "eyJheader.eyJpayload.signature",
                "cookie": "never-persist-cookie", "assertion": "never-persist-assertion"})
        def command(*args, check=True, **kwargs):
            calls.append(args)
            rc, stdout = 0, ""
            if args[1] == "inspect":
                if fault == "foreign": info["Config"]["Labels"][b.LABEL_OWNER] = "foreign"
                if fault == "image": info["Image"] = INDEX
                if fault == "identity": info["Id"] = 'f' * 64
                stdout = json.dumps([info])
            elif args[1] == "logs":
                raw = logs if fault != "no-fingerprint" else json.dumps({"msg": "not loaded: connector config loaded"})
                rc = 17 if fault == "logs-failed" else 0
                stdout = json.dumps(b.connector_log_records((("stdout", io.BytesIO(raw.encode())),)))
                if rc:
                    stdout = json.dumps({"records": [], "loaded_event": None, "counts": {"failed_log_streams_omitted": 2}})
            elif args[1] == "exec":
                self.assertEqual(args, ("container", "exec", CID, "wget", "-q", "-T", "2", "-O", "-",
                                        "http://127.0.0.1:8080/health"))
                self.assertEqual(kwargs["timeout"], 5)
                polls.append(args)
                rc, stdout = health[min(len(polls) - 1, len(health) - 1)]
            elif args[1] == "kill":
                self.assertTrue(polls, "fingerprint alone must not cause a signal")
                self.assertEqual(health[min(len(polls) - 1, len(health) - 1)], (0, '{"status":"healthy"}'))
                rc = 1 if fault == "flush" else 0
            elif args[1] == "stop":
                info["State"].update(Running=False, ExitCode=17 if fault == "exit" else 0)
                rc = 1 if fault == "stop" else 0
            else:
                self.fail("unexpected connector operation " + repr(args))
            return subprocess.CompletedProcess(args, rc, stdout, "never-persist-native-stderr")
        return command, audit, calls

    def test_connector_waits_for_complete_exact_health_before_signal_and_retains_safe_states(self):
        command, audit, calls = self.connector_fixture([(0, '{"status":"unavailable"}'), (0, '{"status":"healthy"}')])
        result = b.connector_shutdown(command, CID, OWNER, "owned", IMAGE, audit)
        self.assertEqual(result["flush_rc"], 0)
        signals = [i for i, args in enumerate(calls) if args[1] == "kill"]
        self.assertEqual(len(signals), 1)
        self.assertEqual(len([args for args in calls[:signals[0]] if args[1] == "exec"]), 2)
        raw = (audit / 'connector-diagnostics.json').read_text()
        record = json.loads(raw)
        self.assertTrue(record['complete'] and record['fingerprint'] and record['healthy'])
        self.assertEqual(record['polls'], 2)
        self.assertTrue(record['pre_stop']['State']['Running'])
        self.assertFalse(record['post_stop']['State']['Running'])
        self.assertEqual(record['refusal_category'], 'none')
        self.assertEqual(record['post_log_rc'], 0)
        for secret in ('never-persist', 'eyJheader', 'TOKEN=', 'Bearer', 'Config', 'Env', 'Error'):
            self.assertNotIn(secret, raw)
        self.assertIn('connector config loaded', raw)

    def connector_semantic_fixture(self, fault=None):
        command, audit, calls = self.connector_fixture([(0, '{"status":"healthy"}')])
        provider_id, provider_image, builder = 'f' * 64, INDEX, CONFIG
        task_image_id = 'sha256:' + '8' * 64
        secret = self.tmp / ('key-' + str(len(list(self.tmp.iterdir()))))
        secret.write_text('csk_private_fixture_admin')
        secret.chmod(0o600)
        config = self.tmp / ('config-' + str(len(list(self.tmp.iterdir()))))
        config.write_text('version: 1')
        raw = self.pair('semantic-raw-' + str(len(list(self.tmp.iterdir()))))
        args = SimpleNamespace(name=CID, owner=OWNER, run_id='owned', image=IMAGE,
            provider_id=provider_id, provider_image=provider_image, builder_image=builder,
            platform='linux/amd64', task_image='alpine:3.25', task_image_id=task_image_id,
            key_file=str(secret), config=str(config), raw_dir=str(raw))
        inspections = {CID: 0, provider_id: 0}
        def inspect(*values, **kwargs):
            if values[:2] == ('image', 'inspect'):
                reference = values[-1]
                is_task = reference == args.task_image
                value = {'Id': task_image_id if is_task else provider_image, 'Os': 'linux', 'Architecture': 'amd64',
                         'RepoTags': [reference], 'Config': {'Labels': {'org.opencontainers.image.revision': OWNER,
                             'caesium.coverage.builder': builder}}}
                if fault == 'image' and not is_task:
                    value['Config']['Labels']['org.opencontainers.image.revision'] = 'foreign'
                return subprocess.CompletedProcess(values, 0, json.dumps([value]), '')
            if values[:2] == ('container', 'inspect'):
                inspections[values[-1]] += 1
                if values[-1] == provider_id:
                    info = self.info()
                    info.update(Id=provider_id, Image=provider_image)
                    info['State'].update(Running=True, StartedAt='2026-10-05T12:00:00Z')
                    if fault == 'provider-restart' and inspections[provider_id] >= 3:
                        info['State']['StartedAt'] = '2026-10-05T12:00:01Z'
                    info['Config']['Labels'][b.LABEL_LANE] = 'base-connectors-provider'
                    info['HostConfig'] = {'NetworkMode': 'container:' + CID}
                    if fault == 'network':
                        info['HostConfig']['NetworkMode'] = 'host'
                    return subprocess.CompletedProcess(values, 0, json.dumps([info]), '')
                result = command(*values, **kwargs)
                info = json.loads(result.stdout)[0]
                if ((fault == 'server-readiness-restart' and inspections[CID] >= 2)
                        or (fault == 'server-preflush-restart' and inspections[CID] >= 4)
                        or (fault == 'server-poststop-restart' and not info['State']['Running'])):
                    info['State']['StartedAt'] = '2026-10-05T12:00:01Z'
                info['NetworkSettings'] = {'Ports': {'8080/tcp': [{'HostIp': '127.0.0.1', 'HostPort': '12345'}],
                    '7240/tcp': [{'HostIp': '127.0.0.1', 'HostPort': '12346'}]}}
                return subprocess.CompletedProcess(values, 0, json.dumps([info]), '')
            return command(*values, **kwargs)
        workflow = {'workflow_id': 'owned-coverage-publication', 'run_id': RUN}
        jobs = {'connector-fixture-publish': '33333333-3333-4333-8333-333333333333',
                'connector-fixture-notify': '44444444-4444-4444-8444-444444444444'}
        correlation = {'id': '55555555-5555-4555-8555-555555555555', 'run_id': TASK,
            'job_id': jobs['connector-fixture-publish'], 'outcome': 'created', 'relation_type': 'delegation',
            'connection_id': 'fixture', 'activity_id': '1', 'activity_type': 'caesium.start',
            'idempotency_key': RUN + '/1', 'source_event_id': 5}
        operation_id = '66666666-6666-4666-8666-666666666666'
        second_run = '77777777-7777-4777-8777-777777777777'
        operator_id = '88888888-8888-4888-8888-888888888888'
        update_id = 'caesium-' + '9' * 64
        actor = {'principal_kind': 'api_key', 'stable_id': operator_id, 'subject': 'operator-prefix',
                 'role': 'operator', 'operation_id': operation_id, 'binding_version': '1'}
        second_hint = {'version': 'v1', 'job_id': jobs['connector-fixture-notify'],
                       'run_id': second_run, 'idempotency_key': RUN + '/2', 'outcome': 'created'}
        receipt = {'id': operation_id, 'connection_id': 'fixture', 'execution_id': 'opaque',
                   'execution': {'connection_id': 'fixture', 'coordinates': workflow},
                   'external_update_id': update_id, 'state': 'accepted', 'actor': actor}
        events = [{'kind': 'fixture_started', 'candidate': OWNER}]
        approved = False
        http_calls = []
        def rpc(name):
            if fault != 'rpc' and not (fault == 'no-update-rpc' and name == 'UpdateWorkflowExecution'):
                events.append({'kind': 'provider_rpc', 'method': '/temporal.api.WorkflowService/' + name})
        def request(base, key, method, path, body=None, headers=None):
            nonlocal approved
            http_calls.append((method, path))
            if path == '/health':
                return {'ready': True, 'sdk': '1.53.0', 'cli': '1.9.1', 'server': 'other' if fault == 'matrix' else '1.32.0'}
            if path == '/evidence':
                return copy.deepcopy(events)
            if path == '/v1/jobdefs/apply':
                self.assertEqual([entry['steps'][0]['image'] for entry in body['definitions']], ['alpine:3.25'] * 2)
                return {'applied': 2}
            if path == '/v1/jobs?limit=100':
                return [{'alias': alias, 'id': identity} for alias, identity in jobs.items()]
            if path == '/v1/auth/keys':
                return {'key': 'csk_' + body['role'], 'api_key': {'id': operator_id, 'key_prefix': body['role'] + '-prefix', 'role': body['role']}}
            if path == '/auth/whoami':
                return {'kind': 'api_key', 'role': 'operator', 'subject': 'operator-prefix'}
            if path == '/configure':
                self.assertEqual(body, {'runner_key': 'csk_runner'})
                return {'configured': True}
            if path == '/start':
                self.assertEqual(body['input']['first_job'], jobs['connector-fixture-publish'])
                events.extend([{'kind': 'workflow_started', **workflow, 'workflow_type': 'publication'},
                    {'kind': 'http_start', 'workflow_id': workflow['workflow_id'], 'activity_id': '1',
                     'hint': {'job_id': correlation['job_id'], 'run_id': TASK, 'idempotency_key': RUN + '/1', 'outcome': 'created'}}])
                return workflow
            if path == '/signal':
                self.assertEqual(body['run_id'], RUN)
                return {'sent': True}
            if '?workflow_type=' in path:
                rpc('ListWorkflowExecutions')
                return {'executions': [{'id': 'opaque', 'reference': {'connection_id': 'fixture', 'coordinates': workflow}}]}
            if path.endswith('/history'):
                rpc('GetWorkflowExecutionHistory')
                return {'run_id': RUN, 'events': [{'event_id': 1}]}
            if path.endswith('/relationships'):
                rpc('DescribeWorkflowExecution')
                rpc('GetWorkflowExecutionHistory')
                return {'correlations': [] if fault == 'correlation' else [correlation]}
            if path.endswith('/external-executions'):
                return {'executions': [] if fault == 'reverse' else [correlation]}
            if '/v1/jobs/' in path:
                second = second_run in path
                return {'id': second_run if second else TASK,
                        'job_id': jobs['connector-fixture-notify' if second else 'connector-fixture-publish'],
                        'status': 'failed' if fault == ('second-run' if second else 'run') else 'succeeded'}
            if '/queries/publication_status' in path:
                self.assertEqual(body, {'binding_name': 'publication', 'binding_version': '1'})
                rpc('DescribeWorkflowExecution')
                if fault != 'no-query-rpc':
                    rpc('QueryWorkflow')
                state = {'stage': 'published' if approved else 'awaiting_approval', 'eligible': True,
                         'approved': approved, 'approval_effects': 1 if approved else 0}
                if approved:
                    state.update(actor=actor, second=second_hint)
                if fault == 'query':
                    state['stage'] = 'starting'
                return {'result': state}
            if '/actions/approve_publication' in path:
                self.assertEqual(key, 'csk_operator')
                self.assertEqual(headers, {'Idempotency-Key': 'owned-approval'})
                self.assertEqual(body['input'], {'note': 'coverage approval'})
                rpc('DescribeWorkflowExecution')
                rpc('UpdateWorkflowExecution')
                if fault == 'extra-update-rpc':
                    rpc('UpdateWorkflowExecution')
                approved = True
                if fault != 'second-admission':
                    events.append({'kind': 'http_start', 'workflow_id': workflow['workflow_id'], 'activity_id': '2', 'hint': second_hint})
                for _ in range(2 if fault == 'duplicate-effect' else 0 if fault == 'effect' else 1):
                    events.append({'kind': 'approval_effect', 'run_id': RUN, 'actor': actor})
                returned = copy.deepcopy(receipt)
                if fault == 'actor':
                    returned['actor']['stable_id'] = 'different'
                if fault == 'action':
                    returned['state'] = 'unknown'
                return {'operation': returned, 'created': True}
            if path.endswith('/operations'):
                if fault == 'operation-list-rpc':
                    rpc('QueryWorkflow')
                return {'operations': [] if fault == 'operation-list' else [receipt]}
            if '/operations/' in path:
                rpc('DescribeWorkflowExecution')
                rpc('PollWorkflowExecutionUpdate')
                return {'operation': {**receipt, 'state': 'unknown' if fault == 'lookup' else 'completed',
                                      'evidence': {'result': {'approved': True}}}}
            if path.startswith('/v1/auth/audit'):
                return [] if fault == 'audit' else [{'actor': 'operator-prefix', 'action': 'connector.action_dispatch',
                    'outcome': 'success', 'metadata': {'operation_id': operation_id, 'stable_id': operator_id,
                    'connection_id': 'fixture', 'execution_id': 'opaque'}}]
            rpc('DescribeWorkflowExecution')
            if fault == 'automatic-query':
                rpc('QueryWorkflow')
            return {'availability': 'available', 'reference': {'connection_id': 'fixture', 'coordinates': workflow}}
        return args, inspect, request, audit, raw, calls, http_calls

    def test_connector_semantic_guard_requires_real_protocol_witness_before_cleanstop_and_raw_receipt(self):
        args, command, request, audit, raw, calls, http_calls = self.connector_semantic_fixture()
        result = b.connector_shutdown(command, CID, OWNER, 'owned', IMAGE, audit,
            semantics=lambda started_at: b.connector_read_semantics(command, args, request=request, expected_started_at=started_at), raw_dir=raw)
        self.assertEqual(result['State']['ExitCode'], 0)
        receipt = json.loads((audit / 'connector-reads.json').read_text())
        self.assertTrue(receipt['complete'] and receipt['verified_delegation'] and receipt['reverse_link'])
        self.assertEqual(receipt['raw_files'], b.raw_files(raw))
        self.assertEqual(receipt['provider_rpc_delta']['QueryWorkflow'], 0)
        self.assertEqual(receipt['action_provider_rpc_delta']['QueryWorkflow'], 2)
        self.assertEqual(receipt['action_provider_rpc_delta']['UpdateWorkflowExecution'], 1)
        self.assertEqual(receipt['actions']['effect_count'], 1)
        self.assertTrue(receipt['actions']['dispatch_audit'] and receipt['actions']['second_local_run_succeeded'])
        self.assertTrue(any(path.endswith('/operations') for _, path in http_calls))
        self.assertTrue(any(path.endswith('/external-executions') for _, path in http_calls))
        self.assertNotIn('csk_', (audit / 'connector-reads.json').read_text())
        self.assertEqual(len([call for call in calls if call[1] == 'kill']), 1)

    def test_connector_semantic_failures_never_signal_or_write_eligible_receipt(self):
        for fault in ('image', 'network', 'matrix', 'rpc', 'correlation', 'reverse', 'run',
                      'server-readiness-restart', 'server-preflush-restart', 'provider-restart',
                      'automatic-query', 'query', 'action', 'actor', 'operation-list', 'operation-list-rpc',
                      'lookup', 'second-admission', 'second-run', 'effect', 'duplicate-effect', 'audit',
                      'no-update-rpc', 'extra-update-rpc', 'no-query-rpc'):
            with self.subTest(fault=fault):
                args, command, request, audit, raw, calls, _ = self.connector_semantic_fixture(fault)
                with self.assertRaises(b.JourneyError):
                    b.connector_shutdown(command, CID, OWNER, 'owned', IMAGE, audit,
                        semantics=lambda started_at: b.connector_read_semantics(command, args, request=request, expected_started_at=started_at), raw_dir=raw)
                self.assertFalse((audit / 'connector-reads.json').exists())
                self.assertFalse(any(call[1] == 'kill' for call in calls))
                self.assertFalse(json.loads((audit / 'connector-diagnostics.json').read_text())['complete'])

    def test_connector_semantic_pass_cannot_hide_missing_counter_or_failed_shutdown(self):
        for fault in ('counters', 'exit', 'server-poststop-restart'):
            with self.subTest(fault=fault):
                args, command, request, audit, raw, calls, _ = self.connector_semantic_fixture(fault)
                if fault == 'counters':
                    next(raw.glob('covcounters.*')).unlink()
                elif fault == 'exit':
                    original = command
                    def command(*values, **kwargs):
                        result = original(*values, **kwargs)
                        if values[:2] == ('container', 'inspect'):
                            records = json.loads(result.stdout)
                            if records[0]['Id'] == CID and not records[0]['State']['Running']:
                                records[0]['State']['ExitCode'] = 17
                                return subprocess.CompletedProcess(values, 0, json.dumps(records), '')
                        return result
                with self.assertRaises(b.JourneyError):
                    b.connector_shutdown(command, CID, OWNER, 'owned', IMAGE, audit,
                        semantics=lambda started_at: b.connector_read_semantics(command, args, request=request, expected_started_at=started_at), raw_dir=raw)
                self.assertFalse((audit / 'connector-reads.json').exists())

    def test_connector_action_receipt_mutations_cannot_forge_or_omit_protocol_proof(self):
        args, command, request, audit, raw, calls, _ = self.connector_semantic_fixture()
        receipt = b.connector_read_semantics(command, args, request=request)
        b.validate_connector_semantic_receipt(receipt)
        for mutation in ('missing-actions', 'hollow-action', 'duplicate-effect', 'forged-rpc-delta',
                         'missing-rpc-evidence', 'forged-rpc-method', 'hidden-automatic-query',
                         'changed-principal', 'missing-second-run'):
            with self.subTest(mutation=mutation):
                value = copy.deepcopy(receipt)
                if mutation == 'missing-actions': value.pop('actions')
                if mutation == 'hollow-action': value['actions']['receipt_lookup'] = False
                if mutation == 'duplicate-effect': value['actions']['effect_count'] = 2
                if mutation == 'forged-rpc-delta': value['action_provider_rpc_delta']['UpdateWorkflowExecution'] = 2
                if mutation == 'missing-rpc-evidence': value.pop('provider_rpc_evidence')
                if mutation == 'forged-rpc-method': value['provider_rpc_evidence']['actions'].append('UnknownMethod')
                if mutation == 'hidden-automatic-query':
                    value['provider_rpc_evidence']['reads'].append('QueryWorkflow')
                    value['provider_rpc_delta']['QueryWorkflow'] = 1
                if mutation == 'changed-principal': value['actions']['principal_kind'] = 'service'
                if mutation == 'missing-second-run': value['actions']['second_run_id'] = value['run_id']
                with self.assertRaises(b.JourneyError): b.validate_connector_semantic_receipt(value)

    def test_connector_optional_headers_only_allow_bounded_idempotency_key(self):
        response = io.BytesIO(b'{}')
        response.status = 201
        response.headers = {'Content-Length': '2'}
        with patch.object(b, 'urlopen', return_value=response) as opened:
            self.assertEqual(b.connector_http('http://127.0.0.1', 'csk_private', 'POST', '/action', {},
                headers={'Idempotency-Key': 'one-explicit-action'}), {})
            sent = opened.call_args.args[0]
            self.assertEqual(sent.get_header('Idempotency-key'), 'one-explicit-action')
            self.assertEqual(sent.get_header('Authorization'), 'Bearer csk_private')
        for headers in ({'Authorization': 'override'}, {'Idempotency-Key': 'bad\r\nheader'},
                        {'Idempotency-Key': ''}, {'Idempotency-Key': 'x' * 257}):
            with self.subTest(headers=headers), patch.object(b, 'urlopen') as opened:
                with self.assertRaises(b.JourneyError):
                    b.connector_http('http://127.0.0.1', 'csk_private', 'POST', '/action', {}, headers=headers)
                opened.assert_not_called()

    def test_connector_never_ready_stopped_and_invalid_complete_json_do_not_signal(self):
        for rc, body in ((0, '{"status":"unhealthy"}'), (0, '{"healthy":true}'),
                         (0, '{"msg":"healthy"}'), (0, '{"status":"healthy"} trailing'),
                         (0, '{"status":"healthy"'), (1, '{"status":"healthy"}')):
            with self.subTest(rc=rc, body=body):
                command, audit, calls = self.connector_fixture([(rc, body)])
                with self.assertRaises(b.JourneyError):
                    b.connector_shutdown(command, CID, OWNER, "owned", IMAGE, audit)
                self.assertFalse(any(args[1] in ('kill', 'stop') for args in calls))
                record = json.loads((audit / 'connector-diagnostics.json').read_text())
                self.assertFalse(record['complete'])
                self.assertEqual(record['refusal_category'], 'never_ready')
                self.assertEqual(record['polls'], 60)
        for fault in ('stopped', 'no-fingerprint', 'foreign', 'image', 'identity', 'logs-failed'):
            with self.subTest(fault=fault):
                command, audit, calls = self.connector_fixture([(0, '{"status":"healthy"}')], fault)
                with self.assertRaises(b.JourneyError):
                    b.connector_shutdown(command, CID, OWNER, "owned", IMAGE, audit)
                self.assertFalse(any(args[1] in ('kill', 'stop') for args in calls))
                record = json.loads((audit / 'connector-diagnostics.json').read_text())
                self.assertFalse(record['complete'])
                self.assertEqual(record['polls'], 60 if fault in ('no-fingerprint', 'logs-failed') else 1)
                if fault == 'logs-failed':
                    self.assertEqual(record['log_rc'], 17)
                    self.assertEqual(record['log_counts']['failed_log_streams_omitted'], 2)
                    self.assertFalse(record['fingerprint'])

    def test_connector_failed_stop_retains_refusal_without_native_secret_or_eligibility(self):
        for fault, category in (('flush', 'flush_failed'), ('stop', 'stop_failed'), ('exit', 'nonzero_exit')):
            with self.subTest(fault=fault):
                command, audit, _ = self.connector_fixture([(0, '{"status":"healthy"}')], fault)
                with self.assertRaises(b.JourneyError):
                    b.connector_shutdown(command, CID, OWNER, "owned", IMAGE, audit)
                raw = (audit / 'connector-diagnostics.json').read_text()
                record = json.loads(raw)
                self.assertFalse(record['complete'])
                self.assertEqual(record['refusal_category'], category)
                self.assertIn('post_stop', record)
                self.assertNotIn('never-persist', raw)
        command, audit, _ = self.connector_fixture([(0, '{"status":"healthy"}')])
        (audit / 'connector-diagnostics.json').write_text('existing evidence')
        with self.assertRaises(FileExistsError):
            b.connector_shutdown(command, CID, OWNER, "owned", IMAGE, audit)
        self.assertEqual((audit / 'connector-diagnostics.json').read_text(), 'existing evidence')

    def test_connector_unknown_errors_logs_and_output_caps_do_not_leak_or_pass(self):
        command, audit, calls = self.connector_fixture([(0, '{"status":"healthy"}')])
        def interrupted(*args, **kwargs):
            if args[1] == 'exec':
                raise RuntimeError('never-persist-native-error csk_neverpersist')
            return command(*args, **kwargs)
        with self.assertRaises(RuntimeError):
            b.connector_shutdown(interrupted, CID, OWNER, 'owned', IMAGE, audit)
        raw = (audit / 'connector-diagnostics.json').read_text()
        self.assertNotIn('never-persist', raw)
        self.assertEqual(json.loads(raw)['exception_type'], 'UnexpectedError')
        self.assertFalse(any(args[1] in ('kill', 'stop') for args in calls))
        logs = b.connector_log_records((("stderr", io.BytesIO((json.dumps({'msg': ['csk_secret'], 'caller': 'csk_secret.go:1',
            'error': 'Bearer private', 'Env': ['TOKEN=private']}) + '\nprivate raw line').encode())),))["records"]
        self.assertNotIn('private', json.dumps(logs))
        self.assertNotIn('csk_secret', json.dumps(logs))
        self.assertEqual(logs[-1]['msg'], '[unstructured log omitted]')
        def process(args, stdout, stderr, **kwargs):
            self.assertEqual(kwargs['timeout'], 10)
            stdout.write(b'x' * (2 * 1024 * 1024 + 1))
            stderr.write(b'never-persist-stderr')
            return subprocess.CompletedProcess(args, 0)
        with patch.object(b.subprocess, 'run', side_effect=process):
            with self.assertRaises(b.JourneyError):
                b.connector_command('container', 'exec', CID, timeout=10)

    def test_connector_nonlog_cap_keeps_static_reason_and_numeric_bound(self):
        command, audit, calls = self.connector_fixture([(0, '{"status":"healthy"}')])
        def oversized(*args, **kwargs):
            if args[1] == 'exec':
                raise b.ConnectorOutputLimit(2 * 1024 * 1024, 2 * 1024 * 1024 + 1)
            return command(*args, **kwargs)
        with self.assertRaises(b.ConnectorOutputLimit):
            b.connector_shutdown(oversized, CID, OWNER, 'owned', IMAGE, audit)
        record = json.loads((audit / 'connector-diagnostics.json').read_text())
        self.assertFalse(record['complete'])
        self.assertEqual(record['refusal_category'], 'nonlog_output_cap')
        self.assertEqual(record['output_limit'], 2 * 1024 * 1024)
        self.assertEqual(record['observed_output_bytes_at_least'], 2 * 1024 * 1024 + 1)
        self.assertFalse(any(args[1] in ('kill', 'stop') for args in calls))

    def actual_connector_log_process(self, program):
        run = subprocess.run
        def child(argv, **kwargs):
            self.assertEqual(argv, ['docker', 'container', 'logs', '--tail', 'all', CID])
            self.assertEqual(kwargs['timeout'], 10)
            self.assertFalse(kwargs['check'])
            # Real child OS stdout/stderr and actual unlinked temp-file spools;
            # no Docker process, application execution or live coverage claim.
            return run([sys.executable, '-c', program], **kwargs)
        with patch.object(b.subprocess, 'run', side_effect=child):
            return b.connector_command('container', 'logs', '--tail', 'all', CID, check=False, timeout=10)

    def test_connector_large_startup_keeps_loaded_proof_apart_from_last100(self):
        result = self.actual_connector_log_process("""import json,sys
print(json.dumps({'msg':'connector config loaded','fingerprint':'a'*64,'token':'never-persist-token'}))
for _ in range(1400): print(json.dumps({'msg':'never-persist-startup'+'x'*250,'error':'csk_neverpersist'}))
print(json.dumps({'msg':'server started'}),file=sys.stderr)
""")
        evidence = json.loads(result.stdout)
        self.assertEqual(result.returncode, 0)
        self.assertGreater(evidence['counts']['stdout_bytes'], 256 * 1024)
        self.assertEqual(evidence['counts']['stdout_lines'], 1401)
        self.assertEqual(evidence['counts']['stderr_lines'], 1)
        self.assertEqual(len(evidence['records']), 100)
        self.assertEqual(evidence['loaded_event']['msg'], 'connector config loaded')
        self.assertEqual(evidence['loaded_event']['stream'], 'stdout')
        self.assertEqual(evidence['loaded_event']['fingerprint'], 'a' * 64)
        self.assertFalse(any(r['msg'] == 'connector config loaded' for r in evidence['records']))
        self.assertLess(len(result.stdout.encode()), 40 * 1024)
        self.assertEqual(result.stderr, '')
        self.assertNotIn('never-persist', result.stdout)
        self.assertNotIn('csk_neverpersist', result.stdout)

    def test_connector_stderr_event_is_real_proof_only_for_successful_log_command(self):
        program = """import json,sys
print('never-persist-stdout')
print(json.dumps({'msg':'connector config loaded','fingerprint':'a'*64,'error':'never-persist-error'}),file=sys.stderr)
for _ in range(1100): print(json.dumps({'msg':'Bearer never-persist-secret'}),file=sys.stderr)
"""
        result = self.actual_connector_log_process(program)
        evidence = json.loads(result.stdout)
        self.assertEqual(evidence['loaded_event']['stream'], 'stderr')
        self.assertEqual(evidence['counts']['stderr_lines'], 1101)
        self.assertEqual(len(evidence['records']), 100)
        self.assertNotIn('never-persist', result.stdout)
        failed = self.actual_connector_log_process(program + '\nsys.exit(17)')
        self.assertEqual(failed.returncode, 17)
        failure = json.loads(failed.stdout)
        self.assertIsNone(failure['loaded_event'])
        self.assertEqual(failure['records'], [])
        self.assertEqual(failure['counts']['failed_log_streams_omitted'], 2)
        self.assertNotIn('connector config loaded', failed.stdout)
        self.assertNotIn('never-persist', failed.stdout)

    def test_connector_real_successful_logs_without_valid_fingerprint_never_signal(self):
        for channel in ('stdout', 'stderr'):
            for fingerprint in ('missing', '', 'a' * 63, 'g' * 64, 123, ['a' * 64]):
                with self.subTest(channel=channel, fingerprint=fingerprint):
                    event = {'msg': 'connector config loaded'}
                    if fingerprint != 'missing':
                        event['fingerprint'] = fingerprint
                    program = "import json,sys\nprint(" + repr(json.dumps(event)) + ",file=sys." + channel + ")"
                    result = self.actual_connector_log_process(program)
                    evidence = json.loads(result.stdout)
                    self.assertEqual(result.returncode, 0)
                    self.assertIsNone(evidence['loaded_event'])
                    command, audit, calls = self.connector_fixture([(0, '{"status":"healthy"}')])
                    def invalid_logs(*args, **kwargs):
                        if args[1] == 'logs':
                            return result
                        return command(*args, **kwargs)
                    with self.assertRaises(b.JourneyError):
                        b.connector_shutdown(invalid_logs, CID, OWNER, 'owned', IMAGE, audit)
                    record = json.loads((audit / 'connector-diagnostics.json').read_text())
                    self.assertFalse(record['complete'] or record['fingerprint'])
                    self.assertTrue(record['healthy'])
                    self.assertEqual(record['refusal_category'], 'never_ready')
                    self.assertEqual(record['polls'], 60)
                    self.assertFalse(any(args[1] in ('kill', 'stop') for args in calls))

    def test_connector_stream_line_bound_cannot_promote_oversized_suffix_or_invalid_utf8(self):
        class BoundedStream(io.BytesIO):
            def read(self, *args):
                raise AssertionError('whole-stream reads are forbidden')
            def readline(self, size=-1):
                self.assert_bound(size)
                return super().readline(size)
            def assert_bound(self, size):
                if size != 64 * 1024 + 1:
                    raise AssertionError('unbounded line read')
        data = (b'x' * (2 * 1024 * 1024) + b'{"msg":"connector config loaded"}\n'
                + b'\xff{"msg":"connector config loaded"}\n'
                + b'{"msg":"server started"}\n')
        evidence = b.connector_log_records((("stdout", BoundedStream(data)),))
        self.assertIsNone(evidence['loaded_event'])
        self.assertEqual(evidence['counts']['oversized_lines'], 1)
        self.assertEqual(evidence['counts']['invalid_utf8_lines'], 1)
        self.assertEqual(evidence['counts']['stdout_bytes'], len(data))
        self.assertEqual(evidence['counts']['stdout_lines'], 3)
        self.assertLess(len(json.dumps(evidence)), 1024)

    def test_missing_base_raws_never_merge_valid_journeys_and_originals_survive(self):
        raw = self.tmp / 'cohort'
        raw.mkdir()
        good = self.pair('journey')
        shell = '''set -eu
source "$1/scripts/coverage-journeys.sh"
ROOT="$1"; RAW="$2"; MERGE_LOG="$4"
COVERAGE_JOURNEY_CLI_DIRS=("$3"); COVERAGE_JOURNEY_SERVER_DIRS=("$3")
gocoverdir_complete() { python3 "$ROOT/scripts/coverage-journeys.py" validate-raw --directory "$1" >/dev/null 2>&1; }
merge_gocoverdirs() { echo called >> "$MERGE_LOG"; }
merge_coverage_journeys
'''
        log = self.tmp / 'merges'
        result = subprocess.run(['bash', '-c', shell, 'hermetic', str(ROOT), str(raw), str(good), str(log)], capture_output=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(log.exists())
        for name in ('cli', 'server'):
            path = raw / name; path.mkdir()
            (path / 'covmeta.actual').write_bytes(b'original meta')
            (path / 'covcounters.actual').write_bytes(b'original counters')
        before = {name: b.raw_files(raw / name) for name in ('cli', 'server')}
        result = subprocess.run(['bash', '-c', shell, 'hermetic', str(ROOT), str(raw), str(good), str(log)], capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(log.read_text().splitlines(), ['called', 'called'])
        self.assertEqual(before, {name: b.raw_files(raw / name) for name in before})

    def test_shell_failed_cleanup_retains_immutable_id(self):
        shell = '''set -eu
source "$1/scripts/coverage-journeys.sh"
ARTIFACTS="$2"; COVERAGE_JOURNEY_ACTIVE_IDS=(owned-id)
coverage_journey_resource() { return 1; }
log() { :; }
if cleanup_coverage_journeys; then exit 9; fi
[[ "${COVERAGE_JOURNEY_ACTIVE_IDS[0]}" == owned-id ]]
'''
        result = subprocess.run(['bash', '-c', shell, 'hermetic', str(ROOT), str(self.tmp)], capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.tmp / 'retained-owned-container-ids.txt').read_text().strip(), 'owned-id')

    def test_shell_remove_owned_guards_each_container_with_its_own_image(self):
        # The auth lane's OpenLDAP fixture is tracked with its own image; its
        # removal (success path and failure cleanup) must be guarded against
        # that image, not the Caesium $IMAGE_ID, or the guard refuses it.
        shell = '''set -eu
source "$1/scripts/coverage-journeys.sh"
ARTIFACTS="$2"; CALLS="$2/calls"
IMAGE_ID=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
LDAP=sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
coverage_journey_resource() {
  local image="${4:-}"
  [[ "$2" == container && -z "$image" ]] && image="$IMAGE_ID"
  printf '%s %s\\n' "$3" "$image" >>"$CALLS"
}
log() { :; }
coverage_journey_track_id server-id
coverage_journey_track_id ldap-id "$LDAP"
coverage_journey_track_id other-id
coverage_journey_remove_owned ldap-id
[[ "${COVERAGE_JOURNEY_ACTIVE_IDS[*]}" == "server-id other-id" ]]
[[ "${COVERAGE_JOURNEY_ACTIVE_ID_IMAGES[*]}" == "$IMAGE_ID $IMAGE_ID" ]]
coverage_journey_track_id ldap-2 "$LDAP"
cleanup_coverage_journeys
'''
        result = subprocess.run(['bash', '-c', shell, 'hermetic', str(ROOT), str(self.tmp)], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        image, ldap = 'sha256:' + 'a' * 64, 'sha256:' + 'b' * 64
        self.assertEqual((self.tmp / 'calls').read_text().splitlines(), [
            f'ldap-id {ldap}', f'server-id {image}', f'other-id {image}', f'ldap-2 {ldap}'])

    def test_index_config_receipts_remain_distinct_and_legacy_works(self):
        for config, index in ((CONFIG, INDEX), (CONFIG, CONFIG)):
            c = self.collector()
            inputs = {'schema_version': 1, 'platform': c.platform, 'docker_socket': c.docker_socket,
              'task_image_id': config, 'task_image_ref': 'alpine:3.25', 'task_archive': '/owned/archive',
              'task_archive_sha256': 'f' * 64, 'podman_privileged_approved': True, 'task_docker_image_id': index}
            data = json.dumps(inputs).encode(); c.backend_inputs_path.write_bytes(data)
            c.backend_inputs_sha256 = hashlib.sha256(data).hexdigest()
            c.docker_stdout = lambda *args: json.dumps([{'Id': index, 'Os': 'linux', 'Architecture': 'arm64', 'RepoTags': ['alpine:3.25']}])
            checked = []
            with patch.object(b, 'backend_module', return_value=SimpleNamespace(archive_identity=lambda *args: checked.append(args))):
                c.load_backend_prerequisites()
            self.assertEqual((c.task_image_id, c.task_docker_image_id), (config, index))
            self.assertEqual(checked[0][2], config)
            c.docker_stdout = lambda *args: json.dumps([{'Id': IMAGE, 'Os': 'linux', 'Architecture': 'arm64', 'RepoTags': ['alpine:3.25']}])
            with patch.object(b, 'backend_module', return_value=SimpleNamespace(archive_identity=lambda *args: None)):
                with self.assertRaises(b.JourneyError): c.load_backend_prerequisites()

    def test_native_running_and_exact_local_cause(self):
        c = self.collector(); c.task_image_id, c.task_docker_image_id, c.task_image_ref = CONFIG, INDEX, 'alpine:3.25'
        c.shutdown_job = {'runtime_id': CID, 'run_id': RUN, 'task_id': TASK}
        c.shutdown_control_dir = self.tmp / 'native-shutdown-control'
        c.shutdown_control_dir.mkdir()
        c.shutdown_control_mount_source_sha256 = hashlib.sha256(str(c.shutdown_control_dir.resolve()).encode()).hexdigest()
        info = {'Id': CID, 'Image': INDEX, 'Name': '/' + TASK + '-' + RUN, 'RestartCount': 0,
          'Config': {'Image': 'alpine:3.25', 'Cmd': ['sh', '-c', c.shutdown_command()]},
          'Mounts': [{'Type': 'bind', 'Source': str(c.shutdown_control_dir.resolve()),
                      'Destination': '/caesium-shutdown-control', 'Mode': '', 'RW': False}],
          'State': {'Running': True, 'Restarting': False, 'OOMKilled': False}}
        c.inspect_container = lambda *args: info
        native = c.native_running()
        self.assertTrue(native['running'])
        self.assertEqual(native['control_mount_source_sha256'], c.shutdown_control_mount_source_sha256)
        self.assertTrue(native['control_mount_read_only'])
        for field, value in (('Running', False), ('OOMKilled', True), ('Restarting', True)):
            info['State'][field] = value
            with self.assertRaises(b.JourneyError): c.native_running()
            info['State'][field] = {'Running': True, 'OOMKilled': False, 'Restarting': False}[field]
        expected_mount = copy.deepcopy(info['Mounts'][0])
        for mutation in (
            lambda mount: mount.update(RW=True, Mode='rw'),
            lambda mount: mount.update(Source=str(self.tmp / 'foreign-control')),
            lambda mount: mount.update(Destination='/wrong-target'),
            lambda mount: mount.update(Type='volume'),
            lambda mount: mount.pop('RW'),
        ):
            info['Mounts'][0] = copy.deepcopy(expected_mount)
            mutation(info['Mounts'][0])
            with self.assertRaises(b.JourneyError): c.native_running()
        info['Mounts'][0] = expected_mount

    def test_cleanup_secret_failure_prevents_publication(self):
        c = self.collector()
        secret = self.tmp / 'private.env'; secret.write_text('secret')
        c.secret_files = [secret]
        with patch.object(Path, 'unlink', side_effect=OSError('injected secret removal error')):
            with self.assertRaises(b.JourneyError): c.cleanup()
        self.assertFalse(c.cleanup_complete)
        self.assertTrue(c.cleanup_errors)
        self.assertIn(secret, c.secret_files)
        self.assertTrue((self.tmp / 'cleanup-incomplete.json').is_file())

    def test_main_cannot_publish_pass_after_cleanup_failure(self):
        events = []
        class Fake:
            def execute(self): events.append('execute'); return {}
            def cleanup(self): events.append('cleanup'); raise b.JourneyError('injected cleanup failure')
            def write_provenance(self, value): events.append('published')
        with patch.object(b, 'parse_args', return_value=SimpleNamespace(mode='sso')), patch.object(b, 'Collector', return_value=Fake()), patch.object(b.signal, 'signal'), contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(b.main(), 1)
        self.assertNotIn('published', events)

    def test_inflight_trigger_posts_to_versioned_public_webhook_and_requires_receipt(self):
        c = self.collector()
        c.run_id = 'owned'
        c.shutdown_job = {'inflight_trigger_path': '/hooks/coverage-shutdown-owned'}
        c.host_api_base = lambda _: 'http://127.0.0.1:8080'
        receipt = {'path': 'coverage-shutdown-owned', 'http_triggers_accepted': 1,
                   'http_runs_started': 1, 'receipt_id': RUN}

        class Response(io.BytesIO):
            def __init__(self, status, payload):
                body = json.dumps(payload).encode()
                super().__init__(body)
                self.status = status
                self.headers = {'Content-Length': str(len(body))}

        requests = []
        def open_request(request, timeout):
            requests.append(request)
            self.assertEqual(request.full_url, 'http://127.0.0.1:8080/v1/hooks/coverage-shutdown-owned')
            self.assertEqual(request.get_method(), 'POST')
            self.assertEqual(json.loads(request.data), {})
            self.assertEqual(timeout, 10)
            return Response(202, receipt)

        with patch.object(b, 'urlopen', side_effect=open_request):
            self.assertEqual(c.fire_shutdown_webhook('owned-server')['receipt_id'], RUN)
        self.assertEqual(len(requests), 1)
        for status, payload in ((200, receipt), (202, dict(receipt, path='foreign')),
                                (202, dict(receipt, http_runs_started=0)),
                                (202, dict(receipt, http_triggers_accepted=0)),
                                (202, dict(receipt, receipt_id='invalid'))):
            with self.subTest(status=status, payload=payload), \
                 patch.object(b, 'urlopen', return_value=Response(status, payload)):
                with self.assertRaises(b.JourneyError):
                    c.fire_shutdown_webhook('owned-server')

    def restart_collector(self, label):
        """A collector at generation 2's boot, with the shutdown task's identity."""
        c = self.collector()
        c.task_image_id, c.task_docker_image_id, c.task_image_ref = CONFIG, INDEX, 'alpine:3.25'
        c.shutdown_control_dir = self.tmp / label
        c.shutdown_control_dir.mkdir()
        c.shutdown_release_path = c.shutdown_control_dir / 'release'
        c.shutdown_control_mount_source_sha256 = hashlib.sha256(str(c.shutdown_control_dir.resolve()).encode()).hexdigest()
        c.shutdown_job = {'job_id': RUN, 'run_id': RUN, 'task_id': TASK, 'task_run_id': TASK, 'runtime_id': CID,
                          'attempt_before_signal': 1,
                          'recovery_mode': 'lost-driver-failure-then-explicit-cli-retry',
                          'inflight_trigger_path': '/hooks/coverage-shutdown-owned',
                          'run_lease_ttl_seconds': b.RUN_LEASE_TTL_SECONDS,
                          'control_mount_source_sha256': c.shutdown_control_mount_source_sha256}
        c.run_id = 'owned'
        c.native_runtime_absent_generations = [1]
        c.server_generations = [{'finished_at': '2026-10-08T12:00:02.600Z'}]
        c.host_runs = [{'id': RUN}]
        c.task_containers = ''
        return c

    def serve_rows(self, c, states):
        """Answer public reads from (run, TaskRun) states, holding on the last."""
        reads = {'records': [state[0] for state in states], 'rows': [state[1] for state in states]}
        def next_state(name):
            return reads[name].pop(0) if len(reads[name]) > 1 else reads[name][0]
        def api_json(_, path):
            if path.endswith('/runs?limit=2'):
                return c.host_runs
            if '/partitions' in path:
                return {'total': 1, 'partitions': [next_state('rows')]}
            return next_state('records')
        c.api_json = api_json
        c.docker_run = lambda *args, **kwargs: subprocess.CompletedProcess(args, 0, c.task_containers, '')

    @staticmethod
    def original_rows(status='running', **task):
        run = {'id': RUN, 'status': status, 'tasks': [dict({'task_id': TASK, 'status': status, 'runtime_id': CID}, **task)]}
        row = {'task_run_id': TASK, 'runtime_id': CID, 'status': status, 'attempt': 1}
        return run, row

    def lost_rows(self, completed_at):
        run, row = self.original_rows('failed', error=b.RUN_DRIVER_LOST_ERROR)
        run.update(error=b.RUN_DRIVER_LOST_ERROR, completed_at=completed_at)
        row.update(error=b.RUN_DRIVER_LOST_ERROR, completed_at=completed_at)
        return run, row

    def test_inflight_trigger_is_accepted_and_starts_nothing(self):
        skip_line = json.dumps({'msg': b.TRIGGER_SKIPPED_LOG, 'job_id': RUN, 'run_id': RUN})
        foreign_line = json.dumps({'msg': b.TRIGGER_SKIPPED_LOG, 'job_id': RUN, 'run_id': TASK})
        accepted = {'status': 202, 'path': '/hooks/coverage-shutdown-owned', 'http_triggers_accepted': 1,
                    'http_runs_started': 1, 'receipt_id': '12345678-1234-4234-8234-123456789abc'}
        for fault in (None, 'no-g1-cleanup', 'second-run', 'new-runtime', 'never-skipped', 'skipped-twice',
                      'already-failed', 'marker', 'other-task-run', 'changed-attempt'):
            with self.subTest(fault=fault):
                c = self.restart_collector('trigger-' + str(fault))
                run, row = self.original_rows()
                after_run, after_row = copy.deepcopy(run), copy.deepcopy(row)
                if fault == 'already-failed':
                    after_run, after_row = self.lost_rows('2026-10-08T12:01:00Z')
                if fault == 'other-task-run':
                    after_row['task_run_id'] = RUN
                if fault == 'changed-attempt':
                    after_row['attempt'] = 2
                self.serve_rows(c, [(run, row), (after_run, after_row)])
                if fault == 'no-g1-cleanup':
                    c.native_runtime_absent_generations = []
                if fault == 'second-run':
                    c.host_runs = [{'id': 'new-run'}, {'id': RUN}]
                if fault == 'new-runtime':
                    c.task_containers = 'f' * 64 + '\n'
                if fault == 'marker':
                    c.shutdown_release_path.write_bytes(b'x')
                logs = iter(['not json\n' + foreign_line])
                c.fire_shutdown_webhook = lambda _: accepted
                def docker_stdout(*args, **kwargs):
                    self.assertEqual(args[:2], ('container', 'logs'))
                    if fault == 'never-skipped':
                        return foreign_line
                    if fault == 'skipped-twice':
                        return skip_line + '\n' + skip_line
                    return next(logs, 'not json\n' + foreign_line + '\n' + skip_line)
                c.docker_stdout = docker_stdout
                clock = iter(range(0, 100000, 10))
                with patch.object(b.time, 'sleep'), patch.object(b.time, 'monotonic', lambda: next(clock)):
                    if fault is None:
                        c.verify_inflight_trigger_started_nothing('owned-server')
                    else:
                        with self.assertRaises(b.JourneyError):
                            c.verify_inflight_trigger_started_nothing('owned-server')
                        continue
                self.assertEqual(c.shutdown_job['inflight_webhook'], accepted)
                self.assertEqual(c.shutdown_job['inflight_trigger'],
                                 {'skip_log_lines': 1, 'run_ids': [RUN], 'task_containers': []})
                self.assertEqual(c.shutdown_job['retained_task_run_id'], TASK)
                self.assertEqual(c.shutdown_job['retained_attempt'], 1)
                self.assertEqual(c.shutdown_job['retained_runtime_id'], CID)
                self.assertTrue(c.shutdown_job['release_marker_absent_before_webhook'])
                self.assertNotIn('generation2_automatic_reexecution', c.shutdown_job)

    def test_recovery_fails_the_exact_run_within_its_lease_bound(self):
        floor, ceiling = b.RUN_RECOVERY_FLOOR_SECONDS, b.RUN_RECOVERY_CEILING_SECONDS
        self.assertEqual((floor, ceiling), (2 * b.RUN_LEASE_TTL_SECONDS, 4 * b.RUN_LEASE_TTL_SECONDS))
        for fault in (None, 'no-trigger-proof', 'before-floor', 'after-ceiling', 'never', 'wrong-error',
                      'task-error', 'row-error', 'other-task-run', 'changed-attempt', 'new-runtime-row',
                      'succeeded', 'pending', 'second-run', 'task-container', 'marker', 'output'):
            with self.subTest(fault=fault):
                c = self.restart_collector('recovery-' + str(fault))
                c.shutdown_job['inflight_trigger'] = {'skip_log_lines': 1, 'run_ids': [RUN], 'task_containers': []}
                if fault == 'no-trigger-proof':
                    del c.shutdown_job['inflight_trigger']
                now = b.datetime.datetime.now(b.datetime.timezone.utc)
                booted = now - b.datetime.timedelta(seconds=20)
                offset = {'before-floor': floor - 1, 'after-ceiling': ceiling + 1}.get(fault, floor + 10)
                completed = (booted + b.datetime.timedelta(seconds=offset)).isoformat().replace('+00:00', 'Z')
                c.inspect_container = lambda _: {'State': {'StartedAt': booted.isoformat().replace('+00:00', 'Z')}}
                run, row = self.original_rows()
                lost_run, lost_row = self.lost_rows(completed)
                if fault == 'wrong-error':
                    lost_run['error'] = 'some other failure'
                if fault == 'task-error':
                    lost_run['tasks'][0]['error'] = 'some other failure'
                if fault == 'row-error':
                    lost_row['error'] = 'some other failure'
                if fault == 'other-task-run':
                    lost_row['task_run_id'] = RUN
                if fault == 'changed-attempt':
                    lost_row['attempt'] = 2
                if fault == 'output':
                    lost_run['tasks'][0]['output'] = {'shutdown': 'lost'}
                states = [(run, row), (lost_run, lost_row)]
                if fault == 'never':
                    states = [(run, row)]
                if fault == 'new-runtime-row':
                    moved_run, moved_row = self.original_rows()
                    moved_row['runtime_id'] = 'f' * 64
                    states = [(run, row), (moved_run, moved_row)]
                if fault == 'succeeded':
                    states = [(run, row), self.original_rows('succeeded')]
                if fault == 'pending':
                    states = [(run, row), self.original_rows('pending')]
                self.serve_rows(c, states)
                if fault == 'second-run':
                    c.host_runs = [{'id': 'new-run'}, {'id': RUN}]
                if fault == 'task-container':
                    c.task_containers = 'f' * 64 + '\n'
                if fault == 'marker':
                    c.shutdown_release_path.write_bytes(b'x')
                clock = iter(range(0, 100000, 40))
                with patch.object(b.time, 'sleep'), patch.object(b.time, 'monotonic', lambda: next(clock)):
                    if fault is None:
                        c.verify_shutdown_job_recovered('owned-server')
                    else:
                        with self.assertRaises(b.JourneyError):
                            c.verify_shutdown_job_recovered('owned-server')
                        self.assertNotIn('recovery', c.shutdown_job)
                        continue
                recovery = c.shutdown_job['recovery']
                self.assertIs(c.shutdown_job['generation2_automatic_reexecution'], False)
                self.assertEqual((recovery['run_status'], recovery['task_status'], recovery['task_run_status']),
                                 ('failed', 'failed', 'failed'))
                self.assertEqual(recovery['error'], b.RUN_DRIVER_LOST_ERROR)
                self.assertEqual((recovery['task_run_id'], recovery['attempt'], recovery['runtime_id']), (TASK, 1, CID))
                self.assertEqual((recovery['floor_seconds'], recovery['ceiling_seconds']), (floor, ceiling))
                self.assertEqual(recovery['elapsed_seconds'], floor + 10)

    def retried_collector(self, label, new_runtime='f' * 64):
        """A collector past recovery, with its retry's CLI and native witnesses."""
        c = self.restart_collector(label)
        c.shutdown_job.update(
            generation2_automatic_reexecution=False,
            recovery={'run_status': 'failed', 'completed_at': '2026-10-08T12:00:02.700Z'})
        c.verify_runtime_absent = lambda generation, runtime_id=None: None
        c.candidate_cli_calls = []
        def candidate_cli(lane, *args, timeout=60):
            c.candidate_cli_calls.append((lane, args, timeout))
            return f'Retrying run {RUN} (job {RUN})'
        c.candidate_cli = candidate_cli
        c.native_running = lambda runtime_id=None: {'runtime_id': runtime_id, 'run_id': RUN, 'task_id': TASK,
            'docker_image_id': INDEX, 'task_config_id': CONFIG,
            'command_sha256': hashlib.sha256(c.shutdown_command().encode()).hexdigest(),
            'control_mount_source_sha256': c.shutdown_control_mount_source_sha256,
            'control_mount_destination': '/caesium-shutdown-control', 'control_mount_read_only': True,
            'running': True}
        return c

    @staticmethod
    def retried_rows(runtime='f' * 64):
        """The reset, running and succeeded rows of one retry on a new runtime."""
        reset_run = {'id': RUN, 'status': 'running', 'tasks': [{'task_id': TASK, 'status': 'pending'}]}
        reset_row = {'task_run_id': TASK, 'status': 'pending', 'attempt': 1}
        split_run = {'id': RUN, 'status': 'running', 'tasks': [{'task_id': TASK, 'status': 'pending'}]}
        split_row = {'task_run_id': TASK, 'runtime_id': runtime, 'status': 'running', 'attempt': 1,
                     'started_at': '2026-10-08T12:00:02.800Z'}
        running_run = {'id': RUN, 'status': 'running', 'tasks': [{'task_id': TASK, 'status': 'running', 'runtime_id': runtime}]}
        running_row = copy.deepcopy(split_row)
        final_run = {'id': RUN, 'status': 'succeeded', 'completed_at': '2026-10-08T12:00:03.900Z',
                     'tasks': [{'task_id': TASK, 'status': 'succeeded', 'runtime_id': runtime,
                                'output': {'shutdown': 'retried-owned'}}]}
        final_row = {'task_run_id': TASK, 'runtime_id': runtime, 'status': 'succeeded', 'attempt': 1,
                     'started_at': '2026-10-08T12:00:02.800Z', 'completed_at': '2026-10-08T12:00:03.800Z'}
        return [(reset_run, reset_row), (split_run, split_row), (running_run, running_row), (final_run, final_row)]

    def retry_clock(self):
        original_datetime = b.datetime.datetime
        observations = iter(('2026-10-08T12:00:03.100Z', '2026-10-08T12:00:03.200Z'))
        class Clock(original_datetime):
            @classmethod
            def now(cls, tz=None):
                return cls.fromisoformat(next(observations).replace('Z', '+00:00'))
        return patch.object(b.datetime, 'datetime', Clock)

    def test_operator_retry_finishes_the_same_taskrun_on_a_new_runtime(self):
        c = self.retried_collector('retry')
        new_runtime = 'f' * 64
        removed = []
        c.verify_runtime_absent = lambda generation, runtime_id=None: removed.append((generation, runtime_id))
        self.serve_rows(c, self.retried_rows(new_runtime))
        order = []
        original_cli, original_native = c.candidate_cli, c.native_running
        def candidate_cli(lane, *args, timeout=60):
            self.assertTrue(c.shutdown_release_marker_absent(), 'release must remain held across the retry')
            order.append('retry-accepted')
            return original_cli(lane, *args, timeout=timeout)
        def native_running(runtime_id=None):
            self.assertTrue(c.shutdown_release_marker_absent(), 'release must remain held during native runtime proof')
            self.assertEqual(runtime_id, new_runtime)
            order.append('native-running')
            return original_native(runtime_id)
        original_release = c.release_shutdown_task
        def release():
            self.assertEqual(order[-1], 'native-running')
            order.append('release')
            return original_release()
        c.candidate_cli, c.native_running, c.release_shutdown_task = candidate_cli, native_running, release
        with self.retry_clock(), patch.object(b.time, 'sleep'):
            c.verify_shutdown_run_retried('owned-server')
        self.assertEqual(order, ['retry-accepted', 'native-running', 'release'])
        self.assertEqual(c.candidate_cli_calls, [('shutdown-retry', ('run', 'retry', '--job-id', RUN, '--run-id', RUN,
                                                                     '--server', c.sp_base), 90)])
        self.assertEqual(c.shutdown_job['retry_cli'], {'lane': 'shutdown-retry', 'accepted': True,
                                                       'output': f'Retrying run {RUN} (job {RUN})'})
        self.assertEqual(c.shutdown_job['final_task_run_id'], TASK)
        self.assertEqual(c.shutdown_job['final_attempt'], 1)
        self.assertEqual(c.shutdown_job['final_runtime_id'], new_runtime)
        self.assertEqual(removed, [(2, new_runtime)])
        self.assertEqual(c.shutdown_job['retry_output'], {'shutdown': 'retried-owned'})
        self.assertTrue(c.shutdown_job['release_marker_after_running_observation'])
        self.assertTrue(c.shutdown_job['retry_runtime_absent_after_completion'])

    def test_release_marker_is_one_shot_and_uses_expected_bytes(self):
        c = self.collector()
        c.task_image_id, c.task_docker_image_id, c.task_image_ref = CONFIG, INDEX, 'alpine:3.25'
        c.run_id = 'owned'
        c.shutdown_control_dir = self.tmp / 'shutdown-control'
        c.shutdown_control_dir.mkdir()
        c.shutdown_release_path = c.shutdown_control_dir / 'release'
        c.shutdown_control_mount_source_sha256 = hashlib.sha256(str(c.shutdown_control_dir.resolve()).encode()).hexdigest()
        c.shutdown_job = {'runtime_id': CID, 'run_id': RUN, 'task_id': TASK, 'task_run_id': TASK,
                          'attempt_before_signal': 1,
                          'control_mount_source_sha256': c.shutdown_control_mount_source_sha256}
        with self.assertRaises(b.JourneyError):
            c.release_shutdown_task()
        c.server_generations = [{'finished_at': '2026-10-04T12:00:02Z'}]
        observed_at = b.datetime.datetime.now(b.datetime.timezone.utc).isoformat().replace('+00:00', 'Z')
        c.shutdown_job['retry_runtime_running'] = {
            'runtime_id': 'f' * 64, 'task_run_id': TASK, 'attempt': 1,
            'task_started_at': '2026-10-07T12:00:03Z', 'observed_at': observed_at,
            'release_marker_absent': True, 'running': True,
            'native': {'runtime_id': 'f' * 64, 'run_id': RUN, 'task_id': TASK,
                       'docker_image_id': INDEX, 'task_config_id': CONFIG,
                       'command_sha256': hashlib.sha256(c.shutdown_command().encode()).hexdigest(),
                       'control_mount_source_sha256': c.shutdown_control_mount_source_sha256,
                       'control_mount_destination': '/caesium-shutdown-control', 'control_mount_read_only': True,
                       'running': True},
        }
        with self.assertRaises(b.JourneyError):
            c.release_shutdown_task()
        c.shutdown_job['recovery'] = {'run_status': 'failed', 'completed_at': '2026-10-07T12:00:02Z'}
        with self.assertRaises(b.JourneyError):
            c.release_shutdown_task()
        c.shutdown_job['retry_cli'] = {'accepted': True}
        c.shutdown_job['recovery']['completed_at'] = '2026-10-07T12:00:04Z'
        with self.assertRaises(b.JourneyError):
            c.release_shutdown_task()
        c.shutdown_job['recovery']['completed_at'] = '2026-10-07T12:00:02Z'
        self.assertTrue(c.shutdown_release_marker_absent())
        marker = c.release_shutdown_task()
        self.assertFalse(c.shutdown_release_marker_absent())
        self.assertEqual(c.shutdown_release_path.read_bytes(), b'release-v1\n')
        self.assertEqual(marker['sha256'], hashlib.sha256(b'release-v1\n').hexdigest())
        with self.assertRaises(b.JourneyError):
            c.release_shutdown_task()

    def test_retry_refuses_changed_ids_same_runtime_failed_or_pre_recovery_completion(self):
        for fault in ('no-recovery', 'marker-before-retry', 'unconfirmed-cli', 'run-id', 'task-id', 'task-run-id',
                      'same-runtime', 'lost-runtime-survives', 'failed-before-release', 'failed', 'early', 'pre-recovery-start',
                      'final-attempt', 'missing-attempt', 'wrong-output', 'runtime-changed-after-observation',
                      'diverged-runtime'):
            with self.subTest(fault=fault):
                new_runtime = CID if fault == 'same-runtime' else 'f' * 64
                c = self.retried_collector('retry-' + fault, new_runtime)
                states = copy.deepcopy(self.retried_rows(new_runtime))
                running_run, running_row = states[2]
                final_run, final_row = states[3]
                if fault == 'no-recovery':
                    del c.shutdown_job['recovery']
                if fault == 'marker-before-retry':
                    c.shutdown_release_path.write_bytes(b'x')
                if fault == 'unconfirmed-cli':
                    c.candidate_cli = lambda *args, **kwargs: 'Retried nothing'
                if fault == 'run-id':
                    final_run['id'] = '99999999-9999-4999-8999-999999999999'
                if fault == 'task-id':
                    final_run['tasks'][0]['task_id'] = '88888888-8888-4888-8888-888888888888'
                if fault == 'task-run-id':
                    final_row['task_run_id'] = '77777777-7777-4777-8777-777777777777'
                if fault == 'lost-runtime-survives':
                    states[0][1]['runtime_id'] = CID
                if fault == 'failed-before-release':
                    states[1][1]['status'] = 'failed'
                if fault == 'failed':
                    final_run['status'] = final_run['tasks'][0]['status'] = final_row['status'] = 'failed'
                if fault == 'early':
                    final_run['completed_at'] = final_row['completed_at'] = '2026-10-08T12:00:01Z'
                if fault == 'pre-recovery-start':
                    running_row['started_at'] = states[1][1]['started_at'] = '2026-10-08T12:00:02.650Z'
                if fault == 'final-attempt':
                    final_row['attempt'] = 2
                if fault == 'missing-attempt':
                    final_row.pop('attempt')
                if fault == 'wrong-output':
                    final_run['tasks'][0]['output'] = {}
                if fault == 'runtime-changed-after-observation':
                    final_run['tasks'][0]['runtime_id'] = final_row['runtime_id'] = 'e' * 64
                if fault == 'diverged-runtime':
                    running_run['tasks'][0]['runtime_id'] = '0' * 64
                self.serve_rows(c, states)
                with self.retry_clock(), patch.object(b.time, 'sleep'):
                    with self.assertRaises(b.JourneyError):
                        c.verify_shutdown_run_retried('owned-server')

    def test_journey_constants_match_the_go_source(self):
        driver = (ROOT / 'internal/run/run_driver.go').read_text()
        declared = re.search(r'var ErrRunDriverLost = errors\.New\((.*?)\)\n', driver, re.S).group(1)
        self.assertEqual(''.join(re.findall(r'"([^"]*)"', declared)), b.RUN_DRIVER_LOST_ERROR)
        self.assertIn(json.dumps(b.TRIGGER_SKIPPED_LOG), (ROOT / 'internal/job/job.go').read_text())

    def test_server_pins_the_lease_its_recovery_bounds_derive_from(self):
        c = self.collector()
        c.server_env_file = self.tmp / 'server.env'
        c.server_env_file.write_text('CAESIUM_AUTH_OIDC_CLIENT_SECRET=client\nCAESIUM_AUTH_KEY_HASH_SECRET=hash\n')
        self.assertEqual(c.server_environment()['CAESIUM_RUN_LEASE_TTL'], f'{b.RUN_LEASE_TTL_SECONDS}s')

    def test_public_read_never_promotes_partial_valid_json_or_cap_plus_one(self):
        class Stream:
            headers = {}
            def __init__(self, first, fault=False): self.first, self.fault = first, fault
            def read(self, count):
                if self.first is not None:
                    first, self.first = self.first, None
                    return first
                if self.fault: raise OSError('sentinel after valid JSON')
                return b''
        self.assertEqual(b.complete_response_bytes(Stream(b'{}'), 8), b'{}')
        for stream in (Stream(b'{}', True), Stream(b'x' * 9)):
            with self.assertRaises(b.JourneyError): b.complete_response_bytes(stream, 8)
        truncated = Stream(b'{}'); truncated.headers = {'Content-Length': '3'}
        with self.assertRaises(b.JourneyError): b.complete_response_bytes(truncated, 8)

    def test_interrupted_docker_command_is_joined_and_not_evidence(self):
        c = self.collector()
        process = SimpleNamespace(pid=999999, returncode=0)
        calls = []
        def communicate(timeout):
            calls.append(timeout)
            if len(calls) == 1:
                raise subprocess.TimeoutExpired("fault-injected", timeout)
            return "", ""
        process.communicate = communicate
        with patch.object(b.subprocess, "Popen", return_value=process), patch.object(b.os, "killpg") as kill:
            with self.assertRaises(b.JourneyError): c.docker_run("container", "inspect", CID, timeout=1)
        self.assertEqual(calls, [1, 5])
        kill.assert_called_once_with(process.pid, b.signal.SIGTERM)

    def test_failed_cleanup_invalidates_reusable_primary_provenance(self):
        profiles, raw, artifacts = (self.tmp / name for name in ("profiles", "raw", "artifacts"))
        profiles.mkdir(); (raw / "journeys").mkdir(parents=True); artifacts.mkdir()
        paths = [profiles / (source + ".provenance.json") for source in ("cli", "server", "integration", "browser")]
        paths += [raw / "journeys" / "manifest.json", artifacts / "backend-inputs.json"]
        for path in paths:
            path.write_text(json.dumps({"complete": True, "candidate_sha": OWNER}))
            path.chmod(0o400)
        b.invalidate_collection(profiles, raw, artifacts)
        for path in paths:
            value = json.loads(path.read_text())
            self.assertIs(value["complete"], False)
            self.assertIs(value["cleanup_complete"], False)
            self.assertEqual(value["candidate_sha"], OWNER)

    def test_shell_secret_unlink_failure_is_not_success(self):
        secret = self.tmp / "private.env"; secret.write_text("secret")
        shell = '''set -eu
source "$1/scripts/coverage-journeys.sh"
ARTIFACTS="$2"; COVERAGE_JOURNEY_SECRET_FILES=("$3")
rm() { return 1; }
log() { :; }
if cleanup_coverage_journeys; then exit 9; fi
[[ "${COVERAGE_JOURNEY_SECRET_FILES[0]}" == "$3" ]]
'''
        result = subprocess.run(["bash", "-c", shell, "hermetic", str(ROOT), str(self.tmp), str(secret)], capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(secret.exists())

    def test_saved_sso_receipt_requires_original_native_and_timestamp_evidence(self):
        raw = self.tmp / "raw"; raw.mkdir()
        processes = []
        for source, lane in (("cli", "shutdown-apply"), ("cli", "shutdown-start"), ("cli", "shutdown-retry"),
                             ("server", "sso-server-g1"), ("server", "sso-server-g2")):
            directory = raw / lane; directory.mkdir()
            (directory / "covmeta.actual").write_bytes(b"original metadata")
            (directory / "covcounters.actual").write_bytes(b"original counters")
            process = {"schema_version": 1, "source": source, "lane": lane, "kind": "gocoverdir", "module": b.MODULE,
                "candidate_sha": OWNER, "image_id": IMAGE, "complete": True, "missing": False, "killed": False,
                "oom_killed": False, "running": False, "restart_count": 0, "exit_code": 0,
                "container_id": (str(len(processes) + 1) * 64), "raw_dir": lane, "files": b.raw_files(directory),
                "provenance_path": lane + ".json", "flush": "process-exit", "signal": None, "stop_rc": None, "flush_rc": None}
            if source == "server":
                process.update(generation=len(processes) - 2, flush="sigusr2", signal="SIGTERM", stop_rc=0, flush_rc=0,
                    database_mount_sha256="same-db", server_environment_sha256="same-env", finished_at="2026-10-04T12:00:02Z")
            processes.append(process)
        recovered_runtime = "f" * 64
        collector_run_id = "cov-distinct"
        command_collector = self.collector()
        command_collector.run_id = collector_run_id
        hold_command = command_collector.shutdown_command()
        hold_digest = hashlib.sha256(hold_command.encode()).hexdigest()
        control_mount_digest = hashlib.sha256(b'/owned/sso/shutdown-control').hexdigest()
        shutdown = {"job_id": RUN, "run_id": RUN, "task_id": TASK, "task_run_id": TASK, "runtime_id": CID,
            "task_image_id": CONFIG, "initial_run_status": "running", "initial_task_status": "running",
            "control_mount_source_sha256": control_mount_digest,
            "hold_strategy": "read-only-host-release-marker", "hold_command_sha256": hold_digest,
            "release_marker_absent_before_signal": True, "release_marker_absent_before_webhook": True,
            "attempt_before_signal": 1, "retained_attempt": 1, "final_attempt": 1,
            "native_runtime_removed": True, "verified_after_generation": 2,
            "native_runtime_absent_ids_by_generation": {"1": CID, "2": recovered_runtime},
            "retry_runtime_absent_after_completion": True,
            "recovery_mode": "lost-driver-failure-then-explicit-cli-retry", "inflight_trigger_path": "/hooks/coverage-shutdown-" + collector_run_id,
            "run_lease_ttl_seconds": 30,
            "retained_after_generation": 2, "retained_run_status": "running", "retained_task_status": "running",
            "generation2_automatic_reexecution": False,
            "retained_task_run_id": TASK, "retained_runtime_id": CID,
            "inflight_webhook": {"status": 202, "path": "/hooks/coverage-shutdown-" + collector_run_id,
                "http_triggers_accepted": 1, "http_runs_started": 1, "receipt_id": "12345678-1234-4234-8234-123456789abc"},
            "inflight_trigger": {"skip_log_lines": 1, "run_ids": [RUN], "task_containers": []},
            "recovery": {"lease_ttl_seconds": 30, "floor_seconds": 60, "ceiling_seconds": 120,
                "generation2_started_at": "2026-10-04T12:00:03Z", "completed_at": "2026-10-04T12:01:13Z",
                "elapsed_seconds": 70, "run_status": "failed", "task_status": "failed", "task_run_status": "failed",
                "task_run_id": TASK, "attempt": 1, "runtime_id": CID, "error": b.RUN_DRIVER_LOST_ERROR,
                "run_ids": [RUN], "task_containers": [], "release_marker_absent": True},
            "retry_cli": {"lane": "shutdown-retry", "accepted": True, "output": f"Retrying run {RUN} (job {RUN})"},
            "retry_runtime_running": {"runtime_id": recovered_runtime, "task_run_id": TASK, "attempt": 1,
                "task_started_at": "2026-10-04T12:01:14Z", "observed_at": "2026-10-04T12:01:14.500000Z",
                "release_marker_absent": True, "running": True,
                "native": {"runtime_id": recovered_runtime, "run_id": RUN, "task_id": TASK,
                    "docker_image_id": INDEX, "task_config_id": CONFIG, "command_sha256": hold_digest,
                    "control_mount_source_sha256": control_mount_digest,
                    "control_mount_destination": "/caesium-shutdown-control", "control_mount_read_only": True,
                    "running": True}},
            "release_marker_after_running_observation": True,
            "retry_output": {"shutdown": "retried-" + collector_run_id},
            "release_marker": {"strategy": "read-only-host-release-marker", "written": True,
                "sha256": hashlib.sha256(b"release-v1\n").hexdigest(), "written_at": "2026-10-04T12:01:15Z"},
            "final_run_status": "succeeded", "final_task_status": "succeeded", "final_task_run_id": TASK,
            "final_task_run_status": "succeeded", "final_runtime_id": recovered_runtime,
            "run_completed_at": "2026-10-04T12:01:16Z", "task_started_at": "2026-10-04T12:01:14Z",
            "task_completed_at": "2026-10-04T12:01:16Z",
            "native_runtime_absent_after_generation": 2, "native_runtime_absent_generations": [1, 2],
            "native_runtime_cleanup_absences": [{"runtime_id": CID, "absent": True},
                {"runtime_id": recovered_runtime, "absent": True}],
            "replay_restart_elapsed_seconds": 1,
            "native_before_signal": {"running": True, "run_id": RUN, "task_id": TASK, "runtime_id": CID,
                "docker_image_id": INDEX, "task_config_id": CONFIG, "command_sha256": hold_digest,
                "control_mount_source_sha256": control_mount_digest,
                "control_mount_destination": "/caesium-shutdown-control", "control_mount_read_only": True},
            "native_initial_running": {"running": True, "command_sha256": hold_digest,
                "control_mount_source_sha256": control_mount_digest,
                "control_mount_destination": "/caesium-shutdown-control", "control_mount_read_only": True}}
        original = {"complete": True, "missing": False, "killed": False, "candidate_sha": OWNER, "image_id": IMAGE,
            "collector_run_id": collector_run_id,
            "task_image_id": CONFIG, "task_docker_image_id": INDEX, "task_image_ref": "alpine:3.25",
            "server_generations": processes[3:], "cli_processes": processes[:3], "shutdown_cancellation": shutdown}
        inputs = self.tmp / "inputs.json"
        inputs.write_text(json.dumps({"task_image_id": CONFIG, "task_docker_image_id": INDEX, "task_image_ref": "alpine:3.25"}))
        digest = hashlib.sha256(inputs.read_bytes()).hexdigest(); original["backend_inputs_sha256"] = digest
        source = (ROOT / "scripts/coverage-journeys.sh").read_text()
        start = source.index('import datetime\nimport hashlib', source.index('local sso_record='))
        code = source[start:source.index('\nPY\n  then', start)]
        record = self.tmp / "record.json"
        env = {**os.environ, "SSO_RECORD_RAW_ROOT": str(raw.resolve()), "SSO_RECORD_SHA": OWNER,
               "SSO_RECORD_IMAGE_ID": IMAGE, "SSO_RECORD_RUN_ID": collector_run_id, "SSO_RECORD_INPUTS_SHA256": digest}
        for fault in (None, "native", "timestamp", "exit", "flush", "wrong-uuid", "webhook-receipt", "same-runtime", "cleanup", "attempt", "auto-reexecution", "durable-path", "early-release", "not-running-observed", "marker-before-running", "wrong-output", "wrong-absence-identity", "writable-mount",
                      "second-run", "task-container", "no-skip-witness", "recovery-early", "recovery-late", "recovery-wrong-error", "recovery-other-task-run", "recovery-other-runtime", "recovery-ttl-mismatch", "retry-unconfirmed", "retry-before-recovery", "missing-retry-cli-process"):
            value = copy.deepcopy(original)
            if fault == "wrong-uuid":
                value["shutdown_cancellation"]["final_task_run_id"] = RUN
            if fault == "native": value["shutdown_cancellation"]["native_before_signal"]["running"] = False
            if fault == "timestamp": value["shutdown_cancellation"]["task_started_at"] = "2026-10-04T12:00:01Z"
            if fault == "exit": value["server_generations"][0]["exit_code"] = 143
            if fault == "flush": value["server_generations"][0]["flush_rc"] = 1
            if fault == "webhook-receipt": value["shutdown_cancellation"]["inflight_webhook"]["http_runs_started"] = 0
            if fault == "same-runtime": value["shutdown_cancellation"]["final_runtime_id"] = CID
            if fault == "cleanup": value["shutdown_cancellation"]["native_runtime_cleanup_absences"][1]["absent"] = False
            if fault == "attempt": value["shutdown_cancellation"]["final_attempt"] = 2
            if fault == "auto-reexecution": value["shutdown_cancellation"]["generation2_automatic_reexecution"] = True
            if fault == "durable-path":
                value["shutdown_cancellation"]["inflight_trigger_path"] = "/hooks/coverage-shutdown-" + RUN
                value["shutdown_cancellation"]["inflight_webhook"]["path"] = "/hooks/coverage-shutdown-" + RUN
            if fault == "early-release": value["shutdown_cancellation"]["release_marker"]["written_at"] = "2026-10-04T12:01:17Z"
            if fault == "not-running-observed": value["shutdown_cancellation"]["retry_runtime_running"]["native"]["running"] = False
            if fault == "marker-before-running": value["shutdown_cancellation"]["release_marker"]["written_at"] = "2026-10-04T12:01:14Z"
            if fault == "wrong-output": value["shutdown_cancellation"]["retry_output"] = {"shutdown": "wrong-run"}
            if fault == "wrong-absence-identity": value["shutdown_cancellation"]["native_runtime_absent_ids_by_generation"]["2"] = CID
            if fault == "writable-mount": value["shutdown_cancellation"]["retry_runtime_running"]["native"]["control_mount_read_only"] = False
            if fault == "second-run": value["shutdown_cancellation"]["inflight_trigger"]["run_ids"] = [TASK, RUN]
            if fault == "task-container": value["shutdown_cancellation"]["recovery"]["task_containers"] = [recovered_runtime]
            if fault == "no-skip-witness": value["shutdown_cancellation"]["inflight_trigger"]["skip_log_lines"] = 0
            if fault == "recovery-early": value["shutdown_cancellation"]["recovery"]["completed_at"] = "2026-10-04T12:01:02Z"
            if fault == "recovery-late":
                value["shutdown_cancellation"]["recovery"]["generation2_started_at"] = "2026-10-04T11:59:00Z"
                value["server_generations"][0]["finished_at"] = "2026-10-04T11:58:00Z"
            if fault == "recovery-wrong-error": value["shutdown_cancellation"]["recovery"]["error"] = "some other failure"
            if fault == "recovery-other-task-run": value["shutdown_cancellation"]["recovery"]["task_run_id"] = RUN
            if fault == "recovery-other-runtime": value["shutdown_cancellation"]["recovery"]["runtime_id"] = recovered_runtime
            if fault == "recovery-ttl-mismatch": value["shutdown_cancellation"]["recovery"]["lease_ttl_seconds"] = 60
            if fault == "retry-unconfirmed": value["shutdown_cancellation"]["retry_cli"]["accepted"] = False
            if fault == "retry-before-recovery": value["shutdown_cancellation"]["retry_runtime_running"]["task_started_at"] = "2026-10-04T12:01:12Z"
            if fault == "missing-retry-cli-process": value["cli_processes"] = value["cli_processes"][:2]
            for process in value["cli_processes"] + value["server_generations"]:
                (raw / process["provenance_path"]).write_text(json.dumps(process))
            record.write_text(json.dumps(value))
            cli_list, server_list = self.tmp / "cli-list", self.tmp / "server-list"
            for path in (cli_list, server_list): path.unlink(missing_ok=True)
            result = subprocess.run(["python3", "-c", code, str(record), str(inputs), str(cli_list), str(server_list)],
                env=env, capture_output=True)
            if fault is None:
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(cli_list.read_text().splitlines(), ["shutdown-apply", "shutdown-start", "shutdown-retry"])
            else:
                self.assertNotEqual(result.returncode, 0, fault)
                self.assertFalse(cli_list.exists(), fault)

    def test_shell_untrack_last_id_and_keep_another_under_nounset(self):
        shell = '''set -eu
source "$1/scripts/coverage-journeys.sh"
coverage_journey_track_id first
coverage_journey_untrack_id first
[[ "${#COVERAGE_JOURNEY_ACTIVE_IDS[@]}" == 0 ]]
coverage_journey_track_id first
coverage_journey_track_id second
coverage_journey_untrack_id first
[[ "${#COVERAGE_JOURNEY_ACTIVE_IDS[@]}" == 1 && "${COVERAGE_JOURNEY_ACTIVE_IDS[0]}" == second ]]
coverage_journey_untrack_id second
[[ "${#COVERAGE_JOURNEY_ACTIVE_IDS[@]}" == 0 ]]
'''
        result = subprocess.run(["bash", "-c", shell, "hermetic", str(ROOT)], capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_audit_extraction_failure_keeps_ownership_and_cannot_pass(self):
        source = (ROOT / "scripts/integration-coverage.sh").read_text()
        start = source.index("extract_audit() {")
        extract = source[start:source.index("\nwrite_fixture() {", start)]
        shell = '''set -eu
source "$1/scripts/coverage-journeys.sh"
ROOT="$1"; ARTIFACTS="$2"; AUDIT="$2"; ID=owned; CANDIDATE_SHA=owner; IMAGE_ID=image; PLATFORM=linux/arm64
CONTAINER_CLI=fake_docker; FAULT="$3"
require_cmd() { :; }
die() { exit 1; }
log() { :; }
coverage_journey_resource() {
  [[ "$1" != remove || "$FAULT" == success ]] || return 1
}
fake_docker() {
  case "$1" in
    create)
      [[ " $* " == *" --name owned-audit-extract "* && " $* " == *" --label caesium.coverage.owner=owner "* && " $* " == *" --label caesium.coverage.run=owned "* && " $* " == *" --label caesium.coverage.lane=audit-extract "* ]] || return 8
      [[ "$FAULT" != create ]] || return 1
      echo immutable-id
      ;;
    cp) [[ "$FAULT" != cp ]] ;;
    *) return 9 ;;
  esac
}
trap 'printf "%s\\n" "${COVERAGE_JOURNEY_PENDING_NAMES[*]}" >"$ARTIFACTS/names"; if ((${#COVERAGE_JOURNEY_ACTIVE_IDS[@]})); then printf "%s\\n" "${COVERAGE_JOURNEY_ACTIVE_IDS[@]}" >"$ARTIFACTS/ids"; fi' EXIT
''' + extract + "\nextract_audit\nprintf PASS\n"
        for fault in ("success", "create", "cp", "remove"):
            case = self.tmp / fault; case.mkdir()
            result = subprocess.run(["bash", "-c", shell, "hermetic", str(ROOT), str(case), fault], capture_output=True)
            if fault == "success":
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout, b"PASS")
            else:
                self.assertNotEqual(result.returncode, 0, fault)
                self.assertNotIn(b"PASS", result.stdout)
                self.assertIn("owned-audit-extract", (case / "names").read_text())
                if fault != "create": self.assertIn("immutable-id", (case / "ids").read_text())

    def test_network_rm_failure_retains_ledger(self):
        c = self.collector(); c.network_id, c.network_attempted = CID, True
        info = {'Id': CID, 'Labels': {b.LABEL_OWNER: OWNER, b.LABEL_RUN: 'owned'}}
        command, _ = self.command(info, fault='rm'); c.docker_run = command
        with self.assertRaises(b.JourneyError): c.cleanup()
        self.assertEqual(c.network_id, CID)
        self.assertFalse(c.cleanup_complete)

# Exercise the sourced cleanup and its embedded Node program without a daemon.
# The bridge maps /fixture and /proc/self/fd onto private host fixtures; the
# production NOFOLLOW/fstat/fchown/fchmod calls still execute unchanged.
GIT_RESTORE_FAKE_RUNTIME = r"""#!/usr/bin/env python3
import json, os, pathlib, subprocess, sys
args = sys.argv[1:]
base = pathlib.Path(os.environ['FAKE_ARTIFACTS'])
state = base / 'native-state.json'
events = base / 'events.jsonl'
mode = os.environ['FAKE_MODE']
cid = 'e' * 64
image = 'sha256:' + 'b' * 64
with events.open('a') as stream:
    stream.write(json.dumps({'op':args[0], 'action':args[1] if args[0]=='resource' else None,
      'reference':args[3] if args[0]=='resource' else None,
      'name':args[args.index('--name')+1] if args[0]=='run' and '--name' in args else None})+'\n')
if args[0] == 'run':
    labels = [args[i+1] for i,arg in enumerate(args[:-1]) if arg=='--label']
    lane_labels = [x for x in labels if x.startswith('caesium.coverage.lane=')]
    assert len(lane_labels)==1, labels
    lane = lane_labels[0].split('=',1)[1]
    if lane=='git-prep-test':
        cid='f'*64
        assert '--rm' not in args and '--pull=never' in args and image in args
        names = [args[i+1] for i,arg in enumerate(args[:-1]) if arg=='--name']
        assert names==['run-owned-journey-git-runner'], names
        assert labels==['caesium.coverage.owner='+'a'*40,
          'caesium.coverage.run=run-owned', 'caesium.coverage.lane=git-prep-test'], labels
        assert args[1]=='-d' and args.count('--label')==3 and args.count('--name')==1
        assert args[-4:]==['sh','scripts/integration-test.sh','-test.run','exact-test-pattern']
        assert args[args.index('--network')+1]=='container:owned-server'
        assert args[args.index('-v')+1]=='/source-root:/source'
        assert '/owned/cli:/coverage-cli:ro' in args
        assert '/owned/docker.sock:/var/run/docker.sock' in args
        assert '/owned/coverage:/coverage' in args
        assert os.environ['FAKE_FIXTURE']+':/fixture:rw' in args
        assert '/raw/journeys/git-sync/evidence:/coverage-evidence:rw' in args
        assert 'CAESIUM_JOBDEF_GIT_SYNC_LANE=true' in args
        value={'Id':cid,'Image':image,'RestartCount':0,
          'State':{'Status':'exited','Running':False,'ExitCode':7 if mode=='runner-error' else 0,
           'OOMKilled':False,'FinishedAt':'2026-10-05T22:00:00Z'},
          'Name':names[0],'lane':lane,
          'labels':{'caesium.coverage.owner':'a'*40,'caesium.coverage.run':'run-owned','caesium.coverage.lane':lane},
          'log':'--- PASS: TestIntegrationTestSuite/TestJobdefGitSyncLocalRepositoryUpdatesAndPrunes\n'}
        state.write_text(json.dumps(value)); print(cid); sys.exit(0)
    required = ['--pull=never', '--name', '--read-only', '--user', '--network', '--entrypoint']
    assert all(x in args for x in required) and '--rm' not in args
    assert args[args.index('--network')+1]=='none' and args[args.index('--user')+1]=='0:0'
    assert args[args.index('--entrypoint')+1]=='node' and image in args
    for label in ['caesium.coverage.owner='+'a'*40, 'caesium.coverage.run=run-owned', 'caesium.coverage.lane=git-prep-restore']:
        assert label in args
    mount = args[args.index('-v')+1]
    assert mount == os.environ['FAKE_FIXTURE']+':/fixture:rw'
    program = args[args.index('-e')+1]
    ids = args[args.index('-e')+2:]
    assert ids[:2] == [str(os.getuid()), str(os.getgid())] and len(ids)==3 and len(ids[2])==64
    bridge = r'''
const bridgeFS = require('fs');
const realOpen = bridgeFS.openSync, realClose = bridgeFS.closeSync, realDir = bridgeFS.opendirSync;
const handles = new Map();
function translate(p) {
  if (p === '/fixture') return process.env.FAKE_FIXTURE;
  const m = /^\/proc\/self\/fd\/(\d+)(.*)$/.exec(p);
  if (!m) return p;
  if (!handles.has(Number(m[1]))) throw Error('missing held parent');
  return handles.get(Number(m[1])) + m[2];
}
bridgeFS.openSync = function(p, ...args) { const path = translate(p); const fd = realOpen(path, ...args); handles.set(fd,path); return fd; };
bridgeFS.closeSync = function(fd) { handles.delete(fd); return realClose(fd); };
bridgeFS.opendirSync = function(p, ...args) { return realDir(translate(p), ...args); };
'''
    env=os.environ.copy()
    if mode=='mount-substituted': env['FAKE_FIXTURE']=os.environ['FAKE_FOREIGN']
    result = subprocess.run(['node', '-e', bridge+'\n'+program, *ids], capture_output=True, text=True,env=env)
    value = {'Id':cid,'Image':image,'RestartCount':0,
      'State':{'Status':'exited','Running':False,'ExitCode':1 if mode=='restore-fail' else result.returncode,
       'OOMKilled':False,'FinishedAt':'2026-10-05T22:00:00Z'},
      'Name':args[args.index('--name')+1], 'lane':'git-prep-restore','log':result.stdout+result.stderr}
    state.write_text(json.dumps(value))
    if mode=='ack-fail': sys.exit(47)
    print('short-id' if mode=='malformed-ack' else cid)
elif args[0] == 'logs':
    value=json.loads(state.read_text()); assert args[1]==value['Id']
    print(value['log'],end='')
elif args[0] == 'resource':
    _,action,kind,reference,*extra=args
    if action=='absent':
        sys.exit(1 if state.exists() or mode=='pending-writer' else 0)
    if mode in ('active-writer','pending-writer'):
        sys.exit(1)
    if not state.exists(): sys.exit(1)
    value=json.loads(state.read_text())
    cid=value['Id']
    assert kind=='container' and reference in (cid,value['Name'])
    assert extra==[image,value['lane']]
    if value.get('labels'):
        assert value['labels']=={'caesium.coverage.owner':'a'*40,
          'caesium.coverage.run':'run-owned','caesium.coverage.lane':value['lane']}
    if action=='owned': print(json.dumps(value))
    elif action=='remove':
        if mode=='remove-fail': sys.exit(1)
        state.unlink(); print(json.dumps({'absent':True,'Id':cid}))
    else: sys.exit(9)
else: sys.exit(9)
"""

GIT_RESTORE_SHELL = r'''set -eu
source "$1/scripts/coverage-journeys.sh"
ARTIFACTS="$2"; ID=run-owned; CONTAINER_CLI="$3"
CANDIDATE_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
BUILDER_RUN_IMAGE=sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
IMAGE_ID="$BUILDER_RUN_IMAGE"; PLATFORM=linux/arm64
COVERAGE_JOURNEY_PREP_POLL_INTERVAL=0
log() { printf '%s\n' "$*" >&2; }
coverage_journey_resource() { "$CONTAINER_CLI" resource "$@"; }
coverage_journey_register_git_dir "$4" || exit 88
case "$FAKE_MODE" in
  active-writer) COVERAGE_JOURNEY_ACTIVE_IDS=(uncertain-writer) ;;
  pending-writer) COVERAGE_JOURNEY_PREP_PENDING_NAMES=(uncertain-writer); COVERAGE_JOURNEY_PREP_PENDING_LANES=(git-prep-test) ;;
  prep-failed) COVERAGE_JOURNEY_PREP_FAILED=true ;;
  changed-root) mv "$4" "$4.old"; mkdir "$4" ;;
  root-symlink) mv "$4" "$4.old"; ln -s "$FAKE_FOREIGN" "$4" ;;
esac
cleanup_coverage_journeys
'''


class GitFixtureOwnershipChecks(unittest.TestCase):
    def exercise(self, mode, unsafe=None):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            artifacts = root / 'artifacts'; (artifacts / 'journeys').mkdir(parents=True)
            fixture = artifacts / 'journeys/git-source-fixture-run-owned.abc123'; fixture.mkdir()
            child = fixture / '.git'; child.mkdir(); (child / 'HEAD').write_text('fixture')
            child.chmod(0o500); (child / 'HEAD').chmod(0o400)
            foreign = root / 'foreign'; foreign.mkdir(); target = foreign / 'untouched'; target.write_text('foreign')
            before = (target.stat().st_uid, target.stat().st_gid, target.stat().st_mode)
            if unsafe=='symlink': (fixture / 'foreign-link').symlink_to(foreign, target_is_directory=True)
            if unsafe=='hardlink': os.link(target, fixture / 'foreign-hardlink')
            if unsafe=='fifo': os.mkfifo(fixture / 'foreign-fifo')
            if unsafe=='depth':
                deep = fixture
                for _ in range(33): deep /= 'child'; deep.mkdir()
            runtime = root / 'fake-runtime'; runtime.write_text(GIT_RESTORE_FAKE_RUNTIME); runtime.chmod(0o700)
            env = os.environ.copy(); env.update(FAKE_ARTIFACTS=str(artifacts), FAKE_FIXTURE=str(fixture), FAKE_MODE=mode, FAKE_FOREIGN=str(foreign))
            shell = GIT_RESTORE_SHELL
            if mode.startswith('runner-'):
                text = (ROOT / 'scripts/coverage-journeys.sh').read_text()
                marker = text.index('# Keep the runner payload separate from lifecycle identity.')
                begin = text.index('      runner_payload_args=(',marker)
                branch = text[begin:text.index('      passes=',begin)]
                writer = '''run_writer() {
local mode=git-sync lane=git-sync test_rc=125 pattern=exact-test-pattern
local runner_name="${ID}-journey-runner-${lane}" server_id=owned-server
local cli_dir=/owned/cli cli_raw=/owned/coverage SOCK=/owned/docker.sock
local ROOT=/source-root lane_dir=/raw/journeys/git-sync
local COVERAGE_GIT_FIXTURE_ROOT="$FAKE_FIXTURE"
local COVERAGE_GIT_SOURCES_JSON='[{"url":"git://owned:9418/coverage.git"}]'
local CAESIUM_EVENT_INGEST_API_KEY=integration-test-key
local runner_log="$ARTIFACTS/journeys/test.log"
local -a runner_args=() runner_payload_args=()
''' + branch + '''
[[ "${runner_args[0]}" == run && " ${runner_args[*]} " == *" --rm "* ]] || exit 88
[[ " ${runner_args[*]} " == *" --name ${ID}-journey-runner-git-sync "* ]] || exit 89
[[ " ${runner_args[*]} " == *" caesium.coverage.lane=git-sync-runner "* ]] || exit 90
[[ "${runner_args[*]}" != *git-prep-test* ]] || exit 91
name_count=0; label_count=0
for arg in "${runner_args[@]}"; do
  [[ "$arg" == --name ]] && ((name_count+=1))
  [[ "$arg" == --label ]] && ((label_count+=1))
done
[[ "$name_count" == 1 && "$label_count" == 3 ]] || exit 92
if [[ "$FAKE_MODE" == runner-error ]]; then [[ "$test_rc" == 7 ]]; else [[ "$test_rc" == 0 ]]; fi
}
run_writer || exit 87
'''
                shell = shell.replace('cleanup_coverage_journeys\n',writer+'cleanup_coverage_journeys\n')
            result = subprocess.run(['/bin/bash','-c',shell,'hermetic',str(ROOT),str(artifacts),str(runtime),str(fixture)], env=env, capture_output=True, timeout=20)
            events = [json.loads(x) for x in (artifacts / 'events.jsonl').read_text().splitlines()] if (artifacts / 'events.jsonl').exists() else []
            if mode in ('success','runner-success') and unsafe is None:
                self.assertEqual(result.returncode,0,result.stderr)
                self.assertFalse(fixture.exists())
                expected=['resource','run','resource','resource','logs','resource']
                self.assertEqual([x['op'] for x in events],expected * (2 if mode=='runner-success' else 1))
                if mode=='runner-success':
                    self.assertEqual(events[1]['name'],'run-owned-journey-git-runner')
                    self.assertEqual(events[7]['name'],'run-owned-journey-git-restore-0')
                    self.assertEqual(events[5]['reference'],'f'*64,
                                     'test writer must be removed by the exact immutable ID')
                    self.assertEqual(events[5]['action'],'remove')
                    self.assertEqual(events[11]['reference'],'e'*64,
                                     'fixture restore helper must also be removed by exact ID')
                self.assertFalse((artifacts / 'native-state.json').exists())
                self.assertIn('ownership-restored',(artifacts / 'journeys/git-restore-run-owned-0.log').read_text())
            else:
                self.assertNotEqual(result.returncode,0,(mode,unsafe,result.stdout,result.stderr))
                self.assertTrue(fixture.exists())
                self.assertEqual((target.stat().st_uid,target.stat().st_gid,target.stat().st_mode),before)
                self.assertTrue((artifacts / 'retained-owned-git-fixture-paths.txt').exists())
                self.assertIn('operator reconciliation required',result.stderr.decode())
                if mode in ('active-writer','pending-writer','prep-failed','changed-root','root-symlink'):
                    self.assertFalse(any(x['op']=='run' for x in events))
                if unsafe:
                    self.assertEqual((child / 'HEAD').stat().st_mode & 0o777,0o400)
                if mode=='remove-fail':
                    self.assertTrue((artifacts / 'native-state.json').exists())
                    self.assertIn('e'*64,(artifacts / 'retained-owned-preparation-container-ids.txt').read_text())
            # Remove only harness-owned files after the refusal assertions.
            child.chmod(0o700) if child.exists() else None

    def test_real_embedded_restore_program_then_checked_removal(self):
        self.exercise('success')

    def test_uncertain_or_failed_writers_prevent_restoration(self):
        for mode in ('active-writer','pending-writer','prep-failed'):
            with self.subTest(mode=mode): self.exercise(mode)

    def test_changed_root_and_root_symlink_refuse_before_allocation(self):
        for mode in ('changed-root','root-symlink'):
            with self.subTest(mode=mode): self.exercise(mode)

    def test_unsafe_descendants_refuse_before_any_permission_change(self):
        for unsafe in ('symlink','hardlink','fifo','depth'):
            with self.subTest(unsafe=unsafe): self.exercise('success',unsafe)

    def test_git_test_writer_is_joined_before_restore_and_error_stays_refused(self):
        self.exercise('runner-success')
        self.exercise('runner-error')

    def test_shared_runner_payload_preserves_all_non_git_lane_arguments(self):
        source = (ROOT / 'scripts/coverage-journeys.sh').read_text()
        marker = source.index('# Keep the runner payload separate from lifecycle identity.')
        begin = source.index('      runner_payload_args=(', marker)
        runner_start = source.index('      runner_args=(', begin)
        end = source.index('      if [[ "$mode" == "git-sync" ]]; then', runner_start)
        production = source[begin:end]
        wrapper = r'''set -euo pipefail
run_mode() {
local mode="$1" lane="$1" test_rc=0 pattern=exact-test-pattern
local runner_name="${ID}-journey-runner-${lane}" server_id=owned-server
local cli_dir=/owned/cli cli_raw=/owned/coverage SOCK=/owned/docker.sock
local ROOT=/source-root lane_dir=/raw/journeys/${lane} auth_env=/owned/auth.env
local CAESIUM_EVENT_INGEST_API_KEY=integration-test-key
local -a runner_args=() runner_payload_args=()
''' + production + r'''
  [[ "${runner_args[0]}" == run && " ${runner_args[*]} " == *" --pull=never "* && " ${runner_args[*]} " == *" --rm "* ]]
  [[ " ${runner_args[*]} " == *" --platform linux/arm64 "* && " ${runner_args[*]} " == *" --name owned-journey-runner-${mode} "* ]]
  [[ " ${runner_args[*]} " == *" --label caesium.coverage.owner=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa "* ]]
  [[ " ${runner_args[*]} " == *" --label caesium.coverage.run=owned "* ]]
  [[ " ${runner_args[*]} " == *" --label caesium.coverage.lane=${mode}-runner "* ]]
  [[ " ${runner_payload_args[*]} " == *" -v /source-root:/source "* ]]
  [[ " ${runner_payload_args[*]} " == *" -v /owned/cli:/coverage-cli:ro "* ]]
  [[ " ${runner_payload_args[*]} " == *" -v /owned/docker.sock:/var/run/docker.sock "* ]]
  [[ " ${runner_payload_args[*]} " == *" -v /owned/coverage:/coverage "* ]]
  [[ " ${runner_payload_args[*]} " == *" --network container:owned-server "* ]]
  [[ " ${runner_payload_args[*]} " == *" -w /source "* ]]
  [[ " ${runner_payload_args[*]} " == *" sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb sh scripts/integration-test.sh -test.run exact-test-pattern "* ]]
  if [[ "$mode" == auth ]]; then
    [[ " ${runner_payload_args[*]} " == *" --env-file /owned/auth.env "* ]]
    [[ " ${runner_payload_args[*]} " == *" CAESIUM_AGENT_AUTH_LANE=true "* ]]
    [[ " ${runner_payload_args[*]} " == *" CAESIUM_IT_AUTH_POLICY=none "* ]]
    [[ " ${runner_payload_args[*]} " == *" CAESIUM_AUTH_MODE=api-key "* ]]
  elif [[ "$mode" == distributed || "$mode" == owner-memory ]]; then
    [[ " ${runner_payload_args[*]} " == *" CAESIUM_EXECUTION_MODE=distributed "* ]]
    if [[ "$mode" == owner-memory ]]; then
      [[ " ${runner_payload_args[*]} " == *" CAESIUM_RUN_OWNER_IN_MEMORY=true "* ]]
    else
      [[ " ${runner_payload_args[*]} " != *CAESIUM_RUN_OWNER_IN_MEMORY* ]]
    fi
  else
    [[ " ${runner_payload_args[*]} " != *CAESIUM_EXECUTION_MODE* ]]
    [[ " ${runner_payload_args[*]} " != *CAESIUM_AGENT_AUTH_LANE* ]]
    [[ " ${runner_payload_args[*]} " != *CAESIUM_IT_AUTH_POLICY* ]]
  fi
}
ID=owned CANDIDATE_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa PLATFORM=linux/arm64
BUILDER_RUN_IMAGE=sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
CAESIUM_MAINTENANCE_JOURNEYS_REQUIRED=true
for mode in local auth distributed owner-memory; do run_mode "$mode"; done
'''
        result=subprocess.run(['/bin/bash','-c',wrapper],capture_output=True,text=True,timeout=10)
        self.assertEqual(result.returncode,0,result.stderr+result.stdout)

    def test_git_sync_lane_uses_prep_owned_identity_and_removes_exact_id(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            artifacts = root / 'artifacts'; (artifacts / 'journeys').mkdir(parents=True)
            raw = root / 'raw'; raw.mkdir()
            fake_bin = root / 'bin'; fake_bin.mkdir()
            prep_id = 'f' * 64
            server_id = 'a' * 64
            image = 'sha256:' + 'b' * 64
            state = root / 'prep-state.json'
            events = root / 'events.jsonl'
            runtime = fake_bin / 'runtime'
            runtime.write_text(r'''#!/usr/bin/env python3
import json, os, pathlib, sys
args=sys.argv[1:]
events=pathlib.Path(os.environ['FAKE_EVENTS'])
def record(value):
    with events.open('a') as out: out.write(json.dumps(value)+'\n')
if args[0]=='run' and '-d' in args:
    name=args[args.index('--name')+1]
    labels=[args[i+1] for i,x in enumerate(args[:-1]) if x=='--label']
    record({'op':'run','name':name,'labels':labels,'args':args})
    if 'git-prep-test' in labels[-1]:
        assert args[1]=='-d' and '--rm' not in args, args
        assert name=='owned-journey-git-runner', name
        assert labels==['caesium.coverage.owner='+'a'*40,'caesium.coverage.run=owned','caesium.coverage.lane=git-prep-test'], labels
        assert args.count('--name')==1 and args.count('--label')==3, args
        assert '-v' in args and os.environ['FAKE_FIXTURE']+':/fixture:rw' in args
        assert '-e' in args and 'CAESIUM_JOBDEF_GIT_SYNC_LANE=true' in args
        state={'Id':'f'*64,'Image':os.environ['FAKE_IMAGE'],'RestartCount':0,
          'Config':{'Labels':{'caesium.coverage.owner':'a'*40,'caesium.coverage.run':'owned','caesium.coverage.lane':'git-prep-test'}},
          'State':{'Status':'exited','Running':False,'ExitCode':0,'OOMKilled':False,'FinishedAt':'2026-10-08T00:00:00Z'}}
        pathlib.Path(os.environ['FAKE_STATE']).write_text(json.dumps(state))
        print('f'*64)
    else:
        print('a'*64)
elif args[0]=='run' and 'wget' in args:
    print('healthy')
elif args[0]=='inspect' and args[1]=='-f':
    print(os.environ['FAKE_SERVER_IMAGE'])
elif args[0]=='logs':
    print('--- PASS: TestIntegrationTestSuite/TestJobdefGitSyncLocalRepositoryUpdatesAndPrunes')
else:
    raise SystemExit('unexpected fake runtime command: '+repr(args))
''')
            runtime.chmod(0o700)
            real_python = sys.executable
            fake_python = fake_bin / 'python3'
            fake_python.write_text('#!/bin/sh\nif [ "$1" = "' + str(ROOT / 'scripts/test_coverage_named_journeys.py') + '" ]; then\n  if [ "${2:-}" = validate-git-receipt ]; then printf \'{"valid":true}\\n\'; fi\n  exit 0\nfi\nexec ' + real_python + ' "$@"\n')
            fake_python.chmod(0o700)
            harness = r'''set -euo pipefail
trap 'rc=$?; printf "ERR rc=%s line=%s cmd=%s\\n" "$rc" "$LINENO" "$BASH_COMMAND" >&2' ERR
source "$1/scripts/coverage-journeys.sh"
ROOT="$1"; ARTIFACTS="$2"; RAW="$3"; CONTAINER_CLI="$4"
ID=owned; CANDIDATE_SHA=$(printf 'a%.0s' {1..40})
IMAGE_ID="sha256:$(printf 'c%.0s' {1..64})"; BUILDER_RUN_IMAGE="sha256:$(printf 'b%.0s' {1..64})"
PLATFORM=linux/amd64; NETWORK=owned-network; SOCK=/owned/docker.sock; SOCK_GID=0
BUILD_CONTEXT='{}'; IMAGE_PROVENANCE=built-by-this-run; IMAGE_VERIFIED=true
COVERAGE_JOURNEY_PREP_POLL_INTERVAL=0
COVERAGE_JOURNEY_SERVER_ENV=(CAESIUM_TEST_FAKE=true)
log() { printf '%s\n' "$*" >&2; }
coverage_journey_server_env() { COVERAGE_JOURNEY_SERVER_ENV=(CAESIUM_TEST_FAKE=true); }
coverage_journey_prepare_git_sync() {
  local lane_dir="$1"
  COVERAGE_GIT_FIXTURE_ROOT="$FAKE_FIXTURE"
  COVERAGE_GIT_SOURCES_JSON='[{"url":"git://owned:9418/coverage.git"}]'
  mkdir -p "$lane_dir/evidence"
  printf '{"fixture":"owned"}\n' >"$lane_dir/evidence/git-sync.json"
}
coverage_journey_resource() {
  local action="$1" kind="$2" ref="$3" image="${4:-}" lane="${5:-}"
  case "$action:$kind:$ref" in
    absent:container:*) return 0 ;;
    owned:container:owned-journey-git-runner|owned:container:$(printf 'f%.0s' {1..64})) cat "$FAKE_STATE" ;;
    stop:container:$(printf 'a%.0s' {1..64}))
      printf '{"flush_rc":0,"stop_rc":0,"State":{"ExitCode":0,"OOMKilled":false,"FinishedAt":"2026-10-08T00:00:01Z"}}\n' ;;
    remove:container:*)
      printf '{"op":"remove","reference":"%s","lane":"%s"}\n' "$ref" "$lane" >>"$FAKE_EVENTS"
      [[ "$ref" == $(printf 'f%.0s' {1..64}) || "$ref" == $(printf 'a%.0s' {1..64}) ]] ;;
    *) printf 'unexpected resource %s %s %s %s\n' "$action" "$kind" "$ref" "$lane" >&2; return 1 ;;
  esac
}
gocoverdir_complete() { return 0; }
coverage_journey_build_named_args() { COVERAGE_JOURNEY_NAMED_ARGS=(--log "$1"); }
coverage_journey_write_record() {
  [[ "$4" == 0 && "$5" -ge 1 && "${10}" == true && "${17}" == true && "${19}" == true ]]
  printf '{"test_rc":%s,"passes":%s,"complete":%s}\n' "$4" "$5" "${10}" >"$RAW/journeys/git-sync/record.json"
}
coverage_journey_run_lane git-sync git-sync exact-test-pattern 1 /owned/cli
[[ -s "$RAW/journeys/git-sync/record.json" ]]
'''
            env = os.environ.copy()
            env.update(PATH=str(fake_bin) + os.pathsep + env.get('PATH',''),
                       FAKE_STATE=str(state), FAKE_EVENTS=str(events), FAKE_FIXTURE=str(root/'fixture'),
                       FAKE_IMAGE=image, FAKE_SERVER_IMAGE='sha256:'+'c'*64)
            (root/'fixture').mkdir()
            completed = subprocess.run(['/bin/bash','-c',harness,'git-sync-lane',str(ROOT),str(artifacts),str(raw),str(runtime)],
                                       env=env,capture_output=True,text=True,timeout=20)
            self.assertEqual(completed.returncode,0,completed.stderr+completed.stdout)
            operations=[json.loads(line) for line in events.read_text().splitlines()]
            prep=[item for item in operations if item.get('op')=='run' and item['name']=='owned-journey-git-runner']
            self.assertEqual(len(prep),1)
            self.assertEqual(prep[0]['labels'],[
                'caesium.coverage.owner='+'a'*40,
                'caesium.coverage.run=owned',
                'caesium.coverage.lane=git-prep-test',
            ])
            self.assertNotIn('--rm',prep[0]['args'])
            self.assertEqual([item for item in operations if item.get('op')=='remove'],[
                {'op':'remove','reference':prep_id,'lane':'git-prep-test'},
                {'op':'remove','reference':server_id,'lane':''},
            ])

    def test_precompiled_test_binary_mounts_and_passes_env_to_lanes(self):
        source = (ROOT / 'scripts/coverage-journeys.sh').read_text()
        marker = source.index('# Keep the runner payload separate from lifecycle identity.')
        begin = source.index('      runner_payload_args=(', marker)
        runner_start = source.index('      runner_args=(', begin)
        end = source.index('      if [[ "$mode" == "git-sync" ]]; then', runner_start)
        production = source[begin:end]
        wrapper = r'''set -euo pipefail
mode=local lane=local test_rc=0 pattern=exact-test-pattern
runner_name="${ID}-journey-runner-${lane}" server_id=owned-server
cli_dir=/owned/cli cli_raw=/owned/coverage SOCK=/owned/docker.sock
ROOT=/source-root lane_dir=/raw/journeys/${lane} auth_env=/owned/auth.env
CAESIUM_EVENT_INGEST_API_KEY=integration-test-key
COVERAGE_JOURNEY_TEST_BINARY=/owned/test-bin/integration.test
declare -a runner_args=() runner_payload_args=()
''' + production + r'''
[[ " ${runner_payload_args[*]} " == *" -v /owned/test-bin:/coverage-test-bin:ro "* ]]
[[ " ${runner_payload_args[*]} " == *" -e CAESIUM_INTEGRATION_TEST_BINARY=/coverage-test-bin/integration.test "* ]]
'''
        env = os.environ.copy()
        env.update(
            ID='owned', CANDIDATE_SHA='a' * 40, PLATFORM='linux/amd64',
            BUILDER_RUN_IMAGE='sha256:' + 'b' * 64, CAESIUM_MAINTENANCE_JOURNEYS_REQUIRED='true',
        )
        result = subprocess.run(['/bin/bash', '-c', wrapper], env=env, capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr + result.stdout)

    def test_parallel_pool_bounds_concurrency_and_attaches_all_five_lanes(self):
        with tempfile.TemporaryDirectory() as tmp:
            script = r'''set -euo pipefail
source "$1"
RAW="$2/raw"
ARTIFACTS="$2/artifacts"
AUDIT="$2/audit"
ACTIVE_DIR="$2/active"
MAX_FILE="$2/max_active"
ID=run5
CANDIDATE_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
IMAGE_ID=sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
COVERAGE_JOURNEY_MAX_PARALLEL=2
mkdir -p "$RAW/journeys" "$ARTIFACTS/journeys" "$AUDIT" "$ACTIVE_DIR"
coverage_journey_log_redacted() { cat; }
coverage_journey_fail() { return 1; }
cleanup_coverage_journeys() { return 0; }
pool_lane() {
  local lane="$1"
  touch "$ACTIVE_DIR/$lane"
  local count
  count="$(ls -1 "$ACTIVE_DIR" | wc -l | awk '{print $1}')"
  printf '%s\n' "$count" >>"$MAX_FILE"
  sleep 0.15
  rm -f "$ACTIVE_DIR/$lane"
  mkdir -p "$RAW/journeys/$lane/cli" "$RAW/journeys/$lane/server"
  python3 - "$RAW/journeys/$lane/provenance.json" "$lane" "$CANDIDATE_SHA" "$IMAGE_ID" <<'PY'
import json, pathlib, sys
path, lane, candidate, image = sys.argv[1:]
pathlib.Path(path).write_text(json.dumps({
  'source':'integration-journey', 'lane':lane, 'complete':True,
  'candidate_sha':candidate, 'image_id':image,
  'raw':{'cli':'cli', 'server':'server'}}))
PY
}
c1=(pool_lane local)
c2=(pool_lane distributed)
c3=(pool_lane owner-memory)
c4=(pool_lane auth)
c5=(pool_lane git-sync)
coverage_journey_run_parallel_pair pool5 \
  local ${#c1[@]} "${c1[@]}" \
  distributed ${#c2[@]} "${c2[@]}" \
  owner-memory ${#c3[@]} "${c3[@]}" \
  auth ${#c4[@]} "${c4[@]}" \
  git-sync ${#c5[@]} "${c5[@]}"
printf 'NAMES=%s\nMAX=%s\n' "${COVERAGE_JOURNEY_NAMES[*]}" "$(sort -n "$MAX_FILE" | tail -n 1)"
'''
            result = subprocess.run(
                ['/bin/bash', '-c', script, 'pool5', str(JOURNEY_SHELL), tmp],
                capture_output=True, text=True, timeout=20,
            )
            self.assertEqual(result.returncode, 0, result.stderr + result.stdout)
            self.assertIn('NAMES=local distributed owner-memory auth git-sync', result.stdout)
            max_line = next(ln for ln in result.stdout.splitlines() if ln.startswith('MAX='))
            self.assertLessEqual(int(max_line.split('=', 1)[1]), 2)

    def test_git_sync_runs_outside_parallel_workers_to_preserve_signal_cleanup(self):
        source = (ROOT / 'scripts/coverage-journeys.sh').read_text()
        block = source.split('coverage_journey_run_parallel_pair integration-lanes', 1)[1].split('|| return 1', 1)[0]
        self.assertNotIn('git-sync', block)
        after = source.split('backend_pid=$!', 1)[1].split('sso_log', 1)[0]
        self.assertIn('coverage_journey_run_lane \\\n    git-sync git-sync', after)

    def test_restore_failure_and_lost_acknowledgement_never_clean_fixture(self):
        for mode in ('restore-fail','ack-fail','malformed-ack','remove-fail','mount-substituted'):
            with self.subTest(mode=mode): self.exercise(mode)


if __name__ == "__main__":
    unittest.main()

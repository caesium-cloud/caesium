package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caesium-cloud/caesium/reagents/internal/protocol"
	"github.com/caesium-cloud/caesium/reagents/internal/tf"
)

// sensitiveCanary is the value of the offline module's `sensitive = true`
// output. Nothing this role emits may contain it.
const sensitiveCanary = "s3cr3t-canary"

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

// stack copies reagents/testdata/offline/stack to a scratch directory and returns a
// config pointing at it.
//
// The module is provider-free by construction (see its README), so every test
// below runs REAL terraform init/plan/apply with no network and no mirror. That
// matters: the phases under test are almost entirely about what Terraform
// actually returns — the -detailed-exitcode boolean, the plan JSON's typed
// fields, the Sensitive flag on an output — and a fake would be a test of the
// fake.
func newStack(t *testing.T) config {
	t.Helper()
	if _, err := os.Stat(terraformPath(t)); err != nil {
		t.Skipf("terraform is not on PATH: %v", err)
	}

	root := filepath.Join(t.TempDir(), "stack")
	src := filepath.Join("..", "..", "testdata", "offline", "stack")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(src, entry.Name())) //nolint:gosec // fixture path.
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, entry.Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return config{
		Root:        root,
		Workspace:   "default",
		ArtifactDir: filepath.Join(root, ".caesium"),
		DataDir:     filepath.Join(root, ".caesium", "tfdata"),
		ExecPath:    terraformPath(t),
	}
}

func terraformPath(t *testing.T) string {
	t.Helper()
	if path := os.Getenv("TF_CLI_PATH"); path != "" {
		return path
	}
	return "/usr/local/bin/terraform"
}

// emit runs one phase and returns the marker lines it actually flushed, so a
// test asserts on what a Caesium task would have read from stdout.
func emit(t *testing.T, phase func(context.Context, config, *protocol.Emitter, io.Writer) error, cfg config) ([]string, error) {
	t.Helper()
	var out, logs bytes.Buffer
	e := protocol.New("test", &out, &logs)
	err := phase(context.Background(), cfg, e, &logs)
	if err != nil {
		// Mirror protocol.Run: an error discards the buffer, so a failing phase
		// emits nothing at all.
		e.FailClosed(err)
	} else if flushErr := e.Flush(); flushErr != nil {
		t.Fatalf("flush: %v", flushErr)
	}
	t.Logf("logs:\n%s", logs.String())
	return markerLines(out.String()), err
}

// emitWithLog is emit, additionally returning what the role wrote to its log
// stream (which is what lands in the task log).
func emitWithLog(t *testing.T, phase func(context.Context, config, *protocol.Emitter, io.Writer) error, cfg config) ([]string, string, error) {
	t.Helper()
	var out, logs bytes.Buffer
	e := protocol.New("test", &out, &logs)
	err := phase(context.Background(), cfg, e, &logs)
	if err != nil {
		e.FailClosed(err)
	} else if flushErr := e.Flush(); flushErr != nil {
		t.Fatalf("flush: %v", flushErr)
	}
	return markerLines(out.String()), logs.String(), err
}

func markerLines(s string) []string {
	var out []string
	for line := range strings.SplitSeq(s, "\n") {
		if strings.HasPrefix(line, "##caesium::") {
			out = append(out, line)
		}
	}
	return out
}

// outputs parses the single ##caesium::output marker from a phase's emission.
func outputs(t *testing.T, lines []string) map[string]string {
	t.Helper()
	for _, line := range lines {
		payload, ok := strings.CutPrefix(line, protocol.OutputMarker+" ")
		if !ok {
			continue
		}
		var values map[string]string
		if err := json.Unmarshal([]byte(payload), &values); err != nil {
			t.Fatalf("output marker is not a string map: %v (%s)", err, payload)
		}
		return values
	}
	return nil
}

func outputRef(t *testing.T, lines []string) map[string]any {
	t.Helper()
	for _, line := range lines {
		payload, ok := strings.CutPrefix(line, protocol.OutputRefMarker+" ")
		if !ok {
			continue
		}
		var ref map[string]any
		if err := json.Unmarshal([]byte(payload), &ref); err != nil {
			t.Fatalf("output-ref marker is not JSON: %v", err)
		}
		return ref
	}
	return nil
}

func branches(lines []string) []string {
	var out []string
	for _, line := range lines {
		if name, ok := strings.CutPrefix(line, protocol.BranchMarker+" "); ok {
			out = append(out, name)
		}
	}
	return out
}

// applyOutputsEnviron renders a published output row the way the Caesium
// server injects it: folded CAESIUM_OUTPUT_<STEP>_<KEY> values plus a dedicated
// authoritative index when any original name would not survive the fold.
func applyOutputsEnviron(t *testing.T, step string, values map[string]string) []string {
	t.Helper()
	prefix := "CAESIUM_OUTPUT_" + tf.NormalizeEnvName(step) + "_"
	environ := make([]string, 0, len(values)+1)
	index := make(map[string]string, len(values))
	needsIndex := false
	for k, v := range values {
		folded := tf.NormalizeEnvName(k)
		environ = append(environ, prefix+folded+"="+v)
		index[folded] = k
		if strings.ToLower(folded) != k {
			needsIndex = true
		}
	}
	if needsIndex {
		encoded, err := json.Marshal(index)
		if err != nil {
			t.Fatal(err)
		}
		environ = append(environ, tf.OutputNamesIndexEnv(step)+"="+string(encoded))
	}
	return environ
}

// plannedEnv makes the proposal a plan phase produced visible to a subsequent
// apply phase exactly the way Caesium does: as CAESIUM_OUTPUT_<STEP>_<KEY>,
// with an output reference exposed as its path plus a companion _DIGEST.
func plannedEnv(t *testing.T, step string, lines []string) {
	t.Helper()
	prefix := "CAESIUM_OUTPUT_" + tf.NormalizeEnvName(step) + "_"
	for k, v := range outputs(t, lines) {
		t.Setenv(prefix+tf.NormalizeEnvName(k), v)
	}
	if ref := outputRef(t, lines); ref != nil {
		key, _ := ref["key"].(string)
		path, _ := ref["path"].(string)
		digest, _ := ref["digest"].(string)
		t.Setenv(prefix+tf.NormalizeEnvName(key), path)
		t.Setenv(prefix+tf.NormalizeEnvName(key)+"_DIGEST", digest)
	}
}

// planForApply stages a proposal before callers apply or override its outputs.
func planForApply(t *testing.T, cfg config, step, phase string) (config, []string) {
	t.Helper()
	lines, err := emit(t, runPlan, cfg)
	if err != nil {
		t.Fatalf("%s: %v", phase, err)
	}
	plannedEnv(t, step, lines)
	cfg.PlanStep = step
	return cfg, lines
}

// ---------------------------------------------------------------------------
// tf-plan
// ---------------------------------------------------------------------------

func TestPlanProposesChangesWithADigestedArtifact(t *testing.T) {
	cfg := newStack(t)
	lines, err := emit(t, runPlan, cfg)
	if err != nil {
		t.Fatalf("tf-plan: %v", err)
	}

	values := outputs(t, lines)
	if values["proposal_kind"] != tf.ProposalKind {
		t.Fatalf("proposal_kind = %q", values["proposal_kind"])
	}
	if values["proposal_artifact"] != "plan" {
		t.Fatalf("proposal_artifact = %q", values["proposal_artifact"])
	}

	// The summary is a JSON-ENCODED STRING, never a nested object:
	// pkg/task.ParseOutput keeps only scalars and would drop the key outright.
	summary, err := tf.DecodeSummary(values["proposal_summary"])
	if err != nil {
		t.Fatalf("proposal_summary does not decode: %v (%q)", err, values["proposal_summary"])
	}
	if summary.Add != 1 || summary.Change != 0 || summary.Destroy != 0 {
		t.Fatalf("summary = %+v, want one create", summary)
	}
	if len(summary.Resources) != 1 || summary.Resources[0].Address != "terraform_data.canary" ||
		summary.Resources[0].Action != "add" {
		t.Fatalf("resource list = %+v", summary.Resources)
	}

	ref := outputRef(t, lines)
	if ref == nil {
		t.Fatal("tf-plan emitted no output-ref for the plan artifact")
	}
	if ref["key"] != "plan" {
		t.Fatalf("output-ref key = %v", ref["key"])
	}
	wantPath := filepath.Join(cfg.ArtifactDir, planFileName)
	if ref["path"] != wantPath {
		t.Fatalf("output-ref path = %v, want %s", ref["path"], wantPath)
	}
	digest, _ := ref["digest"].(string)
	if !protocol.ValidDigest(digest) {
		t.Fatalf("output-ref digest = %q", digest)
	}
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("the referenced plan artifact does not exist: %v", err)
	}
}

// The sensitive output's value is in the plan (Terraform put it there), so the
// only thing between it and dqlite is StripSensitive plus a summary that reads
// nothing but addresses and actions.
func TestPlanNeverEmitsASensitiveValue(t *testing.T) {
	cfg := newStack(t)
	lines, err := emit(t, runPlan, cfg)
	if err != nil {
		t.Fatalf("tf-plan: %v", err)
	}
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, sensitiveCanary) {
		t.Fatalf("a sensitive value reached the emitted markers:\n%s", joined)
	}
	// And prove the value really is in the plan file, so the test is not passing
	// because there was nothing to leak.
	data, err := os.ReadFile(filepath.Join(cfg.ArtifactDir, planFileName)) //nolint:gosec // test-local path.
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(sensitiveCanary)) {
		t.Skip("terraform no longer stores the sensitive value in the plan file; the leak test would be vacuous")
	}
}

// terraform-exec tees a JSON command's raw response into the handle's stdout
// writer as well as into its decoder. For `show -json` that would dump the
// entire unsanitised plan — sensitive_values and all — into the task log on
// every propose step, undoing the strip one line downstream of it.
func TestPlanDoesNotEchoThePlanJSONIntoTheLog(t *testing.T) {
	cfg := newStack(t)
	_, log, err := emitWithLog(t, runPlan, cfg)
	if err != nil {
		t.Fatalf("tf-plan: %v", err)
	}
	for _, forbidden := range []string{sensitiveCanary, `"sensitive_values"`, `"after_sensitive"`, `"prior_state"`} {
		if strings.Contains(log, forbidden) {
			t.Fatalf("the raw plan JSON reached the task log (found %q):\n%s", forbidden, log)
		}
	}
	// The human-readable plan is still there — the point is to suppress the
	// JSON dump, not Terraform's diagnostics.
	if !strings.Contains(log, "terraform_data.canary") {
		t.Fatalf("terraform's own output stopped reaching the log:\n%s", log)
	}
}

// `terraform output -json` prints sensitive values IN FULL — the CLI masks them
// only in its human rendering. With the same tee left connected, every secret
// tf-apply carefully withholds from the output row would land in the task log
// instead.
func TestApplyDoesNotEchoTerraformOutputJSONIntoTheLog(t *testing.T) {
	cfg := newStack(t)
	cfg, _ = planForApply(t, cfg, "plan-offline", "tf-plan")

	_, log, err := emitWithLog(t, runApply, cfg)
	if err != nil {
		t.Fatalf("tf-apply: %v", err)
	}
	if strings.Contains(log, sensitiveCanary) {
		t.Fatalf("the sensitive output value reached the task log:\n%s", log)
	}
}

func TestPlanOnAnAlreadyAppliedStackProposesNothing(t *testing.T) {
	cfg := newStack(t)
	cfg, _ = planForApply(t, cfg, "plan-offline", "first tf-plan")
	if _, err := emit(t, runApply, cfg); err != nil {
		t.Fatalf("tf-apply: %v", err)
	}

	lines, err := emit(t, runPlan, cfg)
	if err != nil {
		t.Fatalf("second tf-plan: %v", err)
	}
	values := outputs(t, lines)
	summary, err := tf.DecodeSummary(values["proposal_summary"])
	if err != nil {
		t.Fatal(err)
	}
	if summary.HasChanges() {
		t.Fatalf("an applied stack still proposes changes: %+v", summary)
	}
	// No artifact and no branch: there is nothing to review and nothing to run.
	if _, present := values["proposal_artifact"]; present {
		t.Fatalf("an empty plan named an artifact: %v", values)
	}
	if ref := outputRef(t, lines); ref != nil {
		t.Fatalf("an empty plan emitted an output-ref: %v", ref)
	}
	if got := branches(lines); len(got) != 0 {
		t.Fatalf("an empty plan emitted a branch marker: %v", got)
	}
}

// The leaf-stack branch form: APPLY_STEP names the successor, and the marker is
// emitted only when there is something to apply.
func TestPlanBranchesToTheApplyStepOnlyWhenThereAreChanges(t *testing.T) {
	cfg := newStack(t)
	cfg.ApplyStep = "apply-offline"

	applyCfg, lines := planForApply(t, cfg, "plan-offline", "tf-plan")
	if got := branches(lines); len(got) != 1 || got[0] != "apply-offline" {
		t.Fatalf("branch markers = %v, want [apply-offline]", got)
	}

	if _, err := emit(t, runApply, applyCfg); err != nil {
		t.Fatalf("tf-apply: %v", err)
	}

	lines, err := emit(t, runPlan, cfg)
	if err != nil {
		t.Fatalf("second tf-plan: %v", err)
	}
	if got := branches(lines); len(got) != 0 {
		t.Fatalf("an empty plan still branched to the apply step: %v", got)
	}
}

// IMPORT_OUTPUTS_FROM is the cross-stack wiring. It has to survive the shape
// Caesium actually delivers upstream outputs in, and it has to tolerate the
// upstream stack exporting values this one never declared — which is the norm,
// since a stack's outputs serve every consumer, not just this one.
func TestPlanImportsUpstreamOutputsAsTerraformVariables(t *testing.T) {
	cfg := newStack(t)
	cfg.ImportOutputsFrom = []string{"apply-network"}
	// The sentinel every tf-apply publishes is part of the shape Caesium
	// actually delivers, and it is what proves the producer ran at all. A
	// happy-path fixture that omitted it would leave the fail-open case — a
	// named producer that is simply absent — cemented as passing.
	t.Setenv("CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED", "3")
	t.Setenv("CAESIUM_OUTPUT_APPLY_NETWORK_GREETING", "imported")
	t.Setenv("CAESIUM_OUTPUT_APPLY_NETWORK_NOT_A_VARIABLE_HERE", "ignored")
	t.Setenv("CAESIUM_OUTPUT_APPLY_NETWORK_PLAN", "/some/path")
	t.Setenv("CAESIUM_OUTPUT_APPLY_NETWORK_PLAN_DIGEST", "sha256:"+strings.Repeat("a", 64))
	t.Setenv("TF_VAR_greeting", "")

	lines, err := emit(t, runPlan, cfg)
	if err != nil {
		t.Fatalf("tf-plan: %v", err)
	}
	if os.Getenv("TF_VAR_greeting") != "imported" {
		t.Fatalf("TF_VAR_greeting = %q, want the upstream output", os.Getenv("TF_VAR_greeting"))
	}
	if os.Getenv("TF_VAR_not_a_variable_here") != "ignored" {
		t.Fatal("an undeclared upstream output was not exported; the import must not filter on this stack's variables")
	}
	// A digest belongs to an output reference, not to a Terraform variable.
	if _, set := os.LookupEnv("TF_VAR_plan_digest"); set {
		t.Fatal("the output reference's companion digest was exported as a variable")
	}
	if len(lines) == 0 {
		t.Fatal("tf-plan emitted nothing")
	}
}

func TestPlanFailuresEmitNoMarkers(t *testing.T) {
	cfg := newStack(t)
	if err := os.WriteFile(filepath.Join(cfg.Root, "broken.tf"), []byte("resource \"nope\" {\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lines, err := emit(t, runPlan, cfg)
	if err == nil {
		t.Fatal("tf-plan succeeded on an unparseable configuration")
	}
	if len(lines) != 0 {
		t.Fatalf("a failed tf-plan emitted markers: %v", lines)
	}
}

// ---------------------------------------------------------------------------
// tf-apply
// ---------------------------------------------------------------------------

func TestApplyAppliesTheProposedArtifactAndPublishesOutputs(t *testing.T) {
	cfg := newStack(t)
	cfg, _ = planForApply(t, cfg, "plan-offline", "tf-plan")

	lines, log, err := emitWithLog(t, runApply, cfg)
	if err != nil {
		t.Fatalf("tf-apply: %v", err)
	}
	values := outputs(t, lines)
	if values["greeting"] != "hello" {
		t.Fatalf("greeting = %q", values["greeting"])
	}
	// A non-scalar output is rendered as compact JSON; emitting it as a nested
	// object would have it silently dropped by pkg/task.ParseOutput.
	if values["structured"] != `{"a":1,"b":"two"}` {
		t.Fatalf("structured = %q", values["structured"])
	}
	if _, present := values[tf.OutputNamesIndexRequiredKey]; present {
		t.Fatal("a snake_case output row claimed to require a name index; that would churn consumer cache keys")
	}
	if _, present := values["token"]; present {
		t.Fatal("the sensitive output was published")
	}
	if strings.Contains(strings.Join(lines, "\n"), sensitiveCanary) {
		t.Fatal("the sensitive value reached the emitted markers")
	}
	if !strings.Contains(log, "withheld 1 sensitive output") {
		t.Fatalf("apply did not report withholding the sensitive output:\n%s", log)
	}
	if _, err := os.Stat(filepath.Join(cfg.Root, "terraform.tfstate")); err != nil {
		t.Fatalf("apply wrote no state: %v", err)
	}
}

// The always-emit rule. A stack whose plan was empty is still the producer its
// consumers read from; an apply that emitted nothing because it had nothing to
// do would look identical to a stack that vanished, and the cascade would
// re-plan or fail every consumer.
func TestApplyWithAnEmptyPlanSkipsTerraformButStillPublishesOutputs(t *testing.T) {
	cfg := newStack(t)
	cfg, _ = planForApply(t, cfg, "plan-offline", "tf-plan")
	if _, err := emit(t, runApply, cfg); err != nil {
		t.Fatalf("first tf-apply: %v", err)
	}

	cfg, _ = planForApply(t, cfg, "plan-offline", "second tf-plan")

	lines, log, err := emitWithLog(t, runApply, cfg)
	if err != nil {
		t.Fatalf("second tf-apply: %v", err)
	}
	if !strings.Contains(log, "not invoking terraform apply") {
		t.Fatalf("apply invoked terraform for an empty plan:\n%s", log)
	}
	values := outputs(t, lines)
	if values["greeting"] != "hello" {
		t.Fatalf("a no-op apply stopped publishing outputs: %v", values)
	}
}

// The plan artifact sits on a volume other steps can write to and decides what
// happens to real infrastructure. Applying it without re-verifying the digest
// would make the propose/apply split decorative.
func TestApplyRefusesAnArtifactThatDoesNotMatchTheProposal(t *testing.T) {
	cfg := newStack(t)
	cfg, _ = planForApply(t, cfg, "plan-offline", "tf-plan")

	planPath := filepath.Join(cfg.ArtifactDir, planFileName)
	if err := os.WriteFile(planPath, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}

	lines, err := emit(t, runApply, cfg)
	if err == nil {
		t.Fatal("tf-apply applied an artifact that does not match its proposal")
	}
	if !strings.Contains(err.Error(), "does not match the proposal") {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(lines) != 0 {
		t.Fatalf("a refused apply emitted markers: %v", lines)
	}
}

// A successful apply has already changed the world. Everything after it —
// reading outputs, rendering them, flushing markers, the process surviving —
// can still fail, and Caesium's retry then hands back the SAME cached plan,
// which Terraform rejects as stale against the state it just advanced. The
// receipt is what turns that wedge into a republish.
func TestApplyRecordsAReceiptAndRepublishesWithoutReApplying(t *testing.T) {
	cfg := newStack(t)
	cfg, planLines := planForApply(t, cfg, "plan-offline", "tf-plan")

	digest, _ := outputRef(t, planLines)["digest"].(string)
	if !protocol.ValidDigest(digest) {
		t.Fatalf("tf-plan reported no artifact digest: %q", digest)
	}
	receipt := applyReceiptPath(cfg.ArtifactDir, digest)

	if _, err := emit(t, runApply, cfg); err != nil {
		t.Fatalf("tf-apply: %v", err)
	}
	if _, err := os.Stat(receipt); err != nil {
		t.Fatalf("a successful apply left no receipt at %s: %v", receipt, err)
	}

	// The retry. Removing the plan artifact makes the point unambiguous: a
	// re-apply cannot even open it, so a green second run can only mean the
	// receipt was honoured. It also stands in for the real retry, where the
	// saved plan is stale against the advanced state.
	if err := os.Remove(filepath.Join(cfg.ArtifactDir, planFileName)); err != nil {
		t.Fatal(err)
	}

	lines, log, err := emitWithLog(t, runApply, cfg)
	if err != nil {
		t.Fatalf("the retry of an already-applied plan failed: %v", err)
	}
	if !strings.Contains(log, "already applied") {
		t.Fatalf("the retry did not report honouring the receipt:\n%s", log)
	}
	// The outputs are the whole reason the retry runs at all.
	values := outputs(t, lines)
	if values["greeting"] != "hello" {
		t.Fatalf("the retry published no outputs: %v", values)
	}
	if values["caesium_outputs_published"] != "2" {
		t.Fatalf("the retry published a different row than the apply would have: %v", values)
	}
}

// The receipt is read by EXISTENCE, and it is written at the moment the process
// is most likely to be killed: right after an apply that took minutes and
// changed real infrastructure. A non-atomic write creates the final name first
// and fills it afterwards, so a crash in that window leaves an empty file at
// exactly the path a retry stats — and the retry skips an apply that never
// completed. The write therefore goes to a sibling temp file and is renamed in.
func TestApplyReceiptIsWrittenAtomically(t *testing.T) {
	cfg := newStack(t)
	cfg, planLines := planForApply(t, cfg, "plan-offline", "tf-plan")

	digest, _ := outputRef(t, planLines)["digest"].(string)
	receipt := applyReceiptPath(cfg.ArtifactDir, digest)

	// A leftover from a write that was killed before its rename. It must not be
	// mistaken for the receipt: the retry has to apply.
	partial := receipt + receiptPartialSuffix
	if err := os.WriteFile(partial, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	_, log, err := emitWithLog(t, runApply, cfg)
	if err != nil {
		t.Fatalf("tf-apply: %v", err)
	}
	if strings.Contains(log, "already applied") {
		t.Fatalf("a half-written receipt was honoured; the apply never ran:\n%s", log)
	}
	if !strings.Contains(log, "Apply complete") {
		t.Fatalf("the apply did not run:\n%s", log)
	}

	// Exactly one receipt survives, at the real path, with its body intact —
	// the sweep that reclaims a crashed write is the same one that prunes an
	// earlier proposal's receipt.
	entries, err := os.ReadDir(cfg.ArtifactDir)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "applied.") {
			found = append(found, entry.Name())
		}
	}
	if len(found) != 1 || filepath.Join(cfg.ArtifactDir, found[0]) != receipt {
		t.Fatalf("receipts in the artifact directory = %v, want just %s", found, filepath.Base(receipt))
	}
	body, err := os.ReadFile(receipt) //nolint:gosec // test-local path.
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), digest) {
		t.Fatalf("the receipt was renamed into place empty or truncated: %q", body)
	}

	// And the finished receipt IS honoured, so the partial-file guard above did
	// not simply break the mechanism.
	if err := os.Remove(filepath.Join(cfg.ArtifactDir, planFileName)); err != nil {
		t.Fatal(err)
	}
	if _, retryLog, err := emitWithLog(t, runApply, cfg); err != nil {
		t.Fatalf("the retry failed: %v", err)
	} else if !strings.Contains(retryLog, "already applied") {
		t.Fatalf("the completed receipt was not honoured:\n%s", retryLog)
	}
}

func TestWriteFileAtomicLeavesNoPartialBehind(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "applied.abc")
	if err := writeFileAtomic(path, []byte("body\n")); err != nil {
		t.Fatalf("writeFileAtomic: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "applied.abc" {
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("directory contains %v, want only the finished file", names)
	}
	// A retry runs in a different container, so the receipt must be readable by
	// more than the user that wrote it.
	info, err := entries[0].Info()
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("receipt mode = %v, want 0644", info.Mode().Perm())
	}

	// A directory that does not exist fails rather than silently succeeding —
	// which is what makes writeApplyReceipt's loud failure reachable.
	if err := writeFileAtomic(filepath.Join(dir, "absent", "applied.abc"), []byte("x")); err == nil {
		t.Fatal("writeFileAtomic succeeded into a directory that does not exist")
	}
}

// A receipt is keyed by the plan it records, so the NEXT proposal — different
// changes, different bytes — must not match it. Otherwise the first apply of a
// stack would suppress every apply after it.
func TestApplyReceiptDoesNotMatchALaterProposal(t *testing.T) {
	cfg := newStack(t)
	cfg, _ = planForApply(t, cfg, "plan-offline", "tf-plan")
	if _, err := emit(t, runApply, cfg); err != nil {
		t.Fatalf("tf-apply: %v", err)
	}

	// A real change, so the next plan is genuinely different: the fixture's
	// canary resource takes its input from var.greeting.
	t.Setenv("TF_VAR_greeting", "hello again")

	cfg, _ = planForApply(t, cfg, "plan-offline", "second tf-plan")

	_, log, err := emitWithLog(t, runApply, cfg)
	if err != nil {
		t.Fatalf("second tf-apply: %v", err)
	}
	if strings.Contains(log, "already applied") {
		t.Fatalf("an earlier receipt suppressed a NEW proposal's apply:\n%s", log)
	}
	if !strings.Contains(log, "Apply complete") {
		t.Fatalf("the second apply did not invoke terraform:\n%s", log)
	}
	// One receipt per stack, not one per apply forever.
	entries, err := os.ReadDir(cfg.ArtifactDir)
	if err != nil {
		t.Fatal(err)
	}
	var receipts []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "applied.") {
			receipts = append(receipts, entry.Name())
		}
	}
	if len(receipts) != 1 {
		t.Fatalf("receipts accumulate on the state volume: %v", receipts)
	}
}

// The bytes that were hashed must be the bytes Terraform reads. Verifying a
// PATH and then reopening it leaves a window in which a concurrent writer on
// the shared volume can substitute the plan, so the private copy is made from
// the same descriptor that was hashed.
func TestStagePlanAppliesTheVerifiedBytesNotThePath(t *testing.T) {
	dir := t.TempDir()
	shared := filepath.Join(dir, planFileName)
	original := []byte("the reviewed plan")
	if err := os.WriteFile(shared, original, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(original)
	p := proposal{ArtifactPath: shared, Digest: protocol.DigestPrefix + hex.EncodeToString(sum[:])}

	staged, cleanup, err := stagePlan(p)
	defer cleanup()
	if err != nil {
		t.Fatalf("stagePlan: %v", err)
	}
	if staged == shared {
		t.Fatal("stagePlan handed back the shared path; terraform would reopen it")
	}

	// The substitution the shared volume makes possible. Everything Terraform
	// is given must be unaffected by it.
	if err := os.WriteFile(shared, []byte("something else entirely"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(staged) //nolint:gosec // test-local path.
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("the staged copy followed the shared path: %q", got)
	}

	cleanup()
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("the apply-private copy outlived the apply: %v", err)
	}
}

func TestStagePlanFailsClosed(t *testing.T) {
	dir := t.TempDir()

	t.Run("a digest that does not match", func(t *testing.T) {
		path := filepath.Join(dir, "mismatch.plan")
		if err := os.WriteFile(path, []byte("tampered"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, cleanup, err := stagePlan(proposal{
			ArtifactPath: path,
			Digest:       protocol.DigestPrefix + strings.Repeat("a", 64),
		})
		defer cleanup()
		if err == nil || !strings.Contains(err.Error(), "does not match the proposal") {
			t.Fatalf("stagePlan accepted bytes that do not match the proposal: %v", err)
		}
	})

	t.Run("a directory in place of the plan", func(t *testing.T) {
		path := filepath.Join(dir, "not-a-file")
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		_, cleanup, err := stagePlan(proposal{
			ArtifactPath: path,
			Digest:       protocol.DigestPrefix + strings.Repeat("a", 64),
		})
		defer cleanup()
		if err == nil {
			t.Fatal("stagePlan accepted something that is not a regular file")
		}
	})

	t.Run("an absent plan", func(t *testing.T) {
		_, cleanup, err := stagePlan(proposal{
			ArtifactPath: filepath.Join(dir, "absent.plan"),
			Digest:       protocol.DigestPrefix + strings.Repeat("a", 64),
		})
		defer cleanup()
		if err == nil {
			t.Fatal("stagePlan accepted a plan that does not exist")
		}
	})
}

func TestApplyRejectsAnIncompleteOrForeignProposal(t *testing.T) {
	base := newStack(t)
	base.PlanStep = "plan-offline"
	prefix := "CAESIUM_OUTPUT_PLAN_OFFLINE_"

	t.Run("no proposal at all", func(t *testing.T) {
		if _, err := emit(t, runApply, base); err == nil {
			t.Fatal("tf-apply ran without a proposal")
		}
	})

	// An ABSENT kind is the dangerous half of the pair: a summary that looks
	// plausible with no discriminator attached was never identified as a
	// terraform.plan.v1 proposal at all.
	t.Run("no proposal kind at all", func(t *testing.T) {
		t.Setenv(prefix+"PROPOSAL_SUMMARY", `{"add":1,"change":0,"destroy":0,"replace":0,"import":0,"outputs":0,"resources":[]}`)
		t.Setenv(prefix+"PROPOSAL_KIND", "")
		lines, err := emit(t, runApply, base)
		if err == nil || !strings.Contains(err.Error(), "named no proposal kind") {
			t.Fatalf("tf-apply accepted a proposal with no kind: %v", err)
		}
		if len(lines) != 0 {
			t.Fatalf("a refused apply emitted markers: %v", lines)
		}
	})

	t.Run("another tool's proposal", func(t *testing.T) {
		t.Setenv(prefix+"PROPOSAL_SUMMARY", `{"add":1,"change":0,"destroy":0,"replace":0,"import":0,"outputs":0,"resources":[]}`)
		t.Setenv(prefix+"PROPOSAL_KIND", "dbt.compile.v1")
		_, err := emit(t, runApply, base)
		if err == nil || !strings.Contains(err.Error(), "cannot apply") {
			t.Fatalf("tf-apply accepted a foreign proposal kind: %v", err)
		}
	})

	t.Run("changes proposed but no artifact", func(t *testing.T) {
		t.Setenv(prefix+"PROPOSAL_SUMMARY", `{"add":1,"change":0,"destroy":0,"replace":0,"import":0,"outputs":0,"resources":[]}`)
		t.Setenv(prefix+"PROPOSAL_KIND", tf.ProposalKind)
		_, err := emit(t, runApply, base)
		if err == nil || !strings.Contains(err.Error(), "named no artifact") {
			t.Fatalf("tf-apply accepted a change proposal with no artifact: %v", err)
		}
	})

	t.Run("artifact named but not located", func(t *testing.T) {
		t.Setenv(prefix+"PROPOSAL_SUMMARY", `{"add":1,"change":0,"destroy":0,"replace":0,"import":0,"outputs":0,"resources":[]}`)
		t.Setenv(prefix+"PROPOSAL_KIND", tf.ProposalKind)
		t.Setenv(prefix+"PROPOSAL_ARTIFACT", "plan")
		_, err := emit(t, runApply, base)
		if err == nil || !strings.Contains(err.Error(), "cannot be verified") {
			t.Fatalf("tf-apply accepted an unlocatable artifact: %v", err)
		}
	})

	// The digest names the apply receipt, so a value carrying a path separator
	// would place that file wherever the environment said.
	t.Run("an artifact digest that is not a digest", func(t *testing.T) {
		t.Setenv(prefix+"PROPOSAL_SUMMARY", `{"add":1,"change":0,"destroy":0,"replace":0,"import":0,"outputs":0,"resources":[]}`)
		t.Setenv(prefix+"PROPOSAL_KIND", tf.ProposalKind)
		t.Setenv(prefix+"PROPOSAL_ARTIFACT", "plan")
		t.Setenv(prefix+"PLAN", filepath.Join(base.ArtifactDir, planFileName))
		t.Setenv(prefix+"PLAN_DIGEST", "sha256:../../escape")
		_, err := emit(t, runApply, base)
		if err == nil || !strings.Contains(err.Error(), "is not a") {
			t.Fatalf("tf-apply accepted a malformed artifact digest: %v", err)
		}
	})

	t.Run("no PLAN_STEP", func(t *testing.T) {
		cfg := base
		cfg.PlanStep = ""
		if _, err := emit(t, runApply, cfg); err == nil {
			t.Fatal("tf-apply ran with no PLAN_STEP")
		}
	})
}

// ---------------------------------------------------------------------------
// tf-drift
// ---------------------------------------------------------------------------

func TestDriftOnACleanStackIsGreen(t *testing.T) {
	cfg := newStack(t)
	applyCfg, _ := planForApply(t, cfg, "plan-offline", "tf-plan")
	if _, err := emit(t, runApply, applyCfg); err != nil {
		t.Fatalf("tf-apply: %v", err)
	}

	lines, err := emit(t, runDrift, cfg)
	if err != nil {
		t.Fatalf("tf-drift: %v", err)
	}
	values := outputs(t, lines)
	if values["drift"] != "false" {
		t.Fatalf("drift = %q, want false", values["drift"])
	}
	if _, present := values["drift_summary"]; present {
		t.Fatalf("a clean stack reported a drift summary: %v", values)
	}
	// Drift writes no artifact: nothing applies a refresh-only plan, so
	// offering one as a reviewable object would invite exactly that.
	if ref := outputRef(t, lines); ref != nil {
		t.Fatalf("tf-drift emitted an artifact reference: %v", ref)
	}
	assertNoStrayArtifacts(t, cfg.ArtifactDir)
}

// The drifted path is proven end to end in test/infra_drift_test.go, which
// needs a provider whose read consults the real world. What is proven HERE is
// the part this role owns and that a scenario cannot easily observe: that the
// output is emitted BEFORE the non-zero exit. Emitting after would leave the
// operator with a red run and no drift summary to act on.
func TestDriftEmitsItsOutputBeforeFailing(t *testing.T) {
	var out, logs bytes.Buffer
	e := protocol.New("tf-drift", &out, &logs)

	if err := e.Output(map[string]string{"drift": "true", "drift_summary": `{"add":0,"change":1,"destroy":0,"replace":0,"import":0,"outputs":0,"resources":[]}`}); err != nil {
		t.Fatal(err)
	}
	if err := e.Flush(); err != nil {
		t.Fatal(err)
	}
	// protocol.Run's failure path discards the buffer; already-flushed lines
	// survive, which is the ordering the drift phase relies on.
	if code := e.FailClosed(errDrift); code == 0 {
		t.Fatal("FailClosed returned a success code")
	}
	if !strings.Contains(out.String(), `"drift":"true"`) {
		t.Fatalf("the drift output did not survive the failure:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "drift_summary") {
		t.Fatalf("the drift summary did not survive the failure:\n%s", out.String())
	}
}

func assertNoStrayArtifacts(t *testing.T, artifactDir string) {
	t.Helper()
	err := filepath.WalkDir(artifactDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.Contains(d.Name(), "refresh") {
			t.Fatalf("tf-drift left a refresh plan in the artifact directory: %s", path)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------------------
// Configuration
// ---------------------------------------------------------------------------

func TestResolveRootPrefersStackRootAndFallsBackToThePartition(t *testing.T) {
	env := map[string]string{"STACK_ROOT": "/src/stacks/network"}
	got, err := resolveRoot(func(k string) string { return env[k] })
	if err != nil || got != "/src/stacks/network" {
		t.Fatalf("resolveRoot = %q, %v", got, err)
	}

	env = map[string]string{
		"SCAN_ROOT":              "/src/stacks",
		"CAESIUM_PARTITION_JSON": `{"key":"app-web","fingerprint":"sha256:aa","dependsOn":["network"],"root":"app-web"}`,
	}
	got, err = resolveRoot(func(k string) string { return env[k] })
	if err != nil || got != "/src/stacks/app-web" {
		t.Fatalf("resolveRoot = %q, %v", got, err)
	}
}

// Every one of these would otherwise plan or apply the WRONG directory, which
// is a deployment nobody asked for.
func TestResolveRootFailsClosed(t *testing.T) {
	cases := map[string]map[string]string{
		"nothing at all":       {},
		"partition, no root":   {"SCAN_ROOT": "/src/stacks", "CAESIUM_PARTITION_JSON": `{"key":"app-web"}`},
		"partition, no key":    {"SCAN_ROOT": "/src/stacks", "CAESIUM_PARTITION_JSON": `{"root":"app-web"}`},
		"root, no scan root":   {"CAESIUM_PARTITION_JSON": `{"key":"a","root":"app-web"}`},
		"absolute root":        {"SCAN_ROOT": "/src/stacks", "CAESIUM_PARTITION_JSON": `{"key":"a","root":"/etc"}`},
		"escaping root":        {"SCAN_ROOT": "/src/stacks", "CAESIUM_PARTITION_JSON": `{"key":"a","root":"../../etc"}`},
		"partition not object": {"SCAN_ROOT": "/src/stacks", "CAESIUM_PARTITION_JSON": `not json`},
		// The embedded ".." is the one a leading-".." prefix test misses:
		// filepath.Join CLEANS, so this begins with a directory name and still
		// lands outside the scan root.
		"embedded ..": {"SCAN_ROOT": "/src/stacks", "CAESIUM_PARTITION_JSON": `{"key":"a","root":"stack/../../state"}`},
		"embedded .. deeper": {
			"SCAN_ROOT":              "/src/stacks",
			"CAESIUM_PARTITION_JSON": `{"key":"a","root":"a/b/../../../../etc"}`,
		},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := resolveRoot(func(k string) string { return env[k] }); err == nil {
				t.Fatalf("resolveRoot accepted %s", name)
			}
		})
	}
}

// A partition root that is a symlink out of the scanned tree escapes without
// any ".." at all, so lexical cleaning alone cannot catch it. The two mounts a
// real pipeline has — `src` and `state` — are exactly the shape this stands in
// for: planning `state` instead of `src` would apply a tree nobody reviewed.
func TestResolveRootRefusesASymlinkEscape(t *testing.T) {
	base := t.TempDir()
	scanRoot := filepath.Join(base, "src", "stacks")
	outside := filepath.Join(base, "state")
	for _, dir := range []string{scanRoot, outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(scanRoot, "escape")); err != nil {
		t.Skipf("symlinks are unavailable here: %v", err)
	}

	env := map[string]string{
		"SCAN_ROOT":              scanRoot,
		"CAESIUM_PARTITION_JSON": `{"key":"a","root":"escape"}`,
	}
	if got, err := resolveRoot(func(k string) string { return env[k] }); err == nil {
		t.Fatalf("resolveRoot accepted a symlink out of the scanned tree: %q", got)
	}

	// The discriminating half: a REAL stack directory beside it still resolves,
	// so the check is containment rather than "refuse anything interesting".
	if err := os.MkdirAll(filepath.Join(scanRoot, "app-web"), 0o755); err != nil {
		t.Fatal(err)
	}
	env["CAESIUM_PARTITION_JSON"] = `{"key":"a","root":"app-web"}`
	got, err := resolveRoot(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("a legitimate stack root was refused: %v", err)
	}
	if got != filepath.Join(scanRoot, "app-web") {
		t.Fatalf("resolveRoot = %q, want %q", got, filepath.Join(scanRoot, "app-web"))
	}
}

// The mount point itself being a symlink is the normal case on a container
// runtime that stages volumes behind one. Resolving only the target would then
// report every legitimate root as an escape.
func TestResolveRootToleratesASymlinkedScanRoot(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real", "stacks")
	if err := os.MkdirAll(filepath.Join(real, "app-web"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "src")
	if err := os.Symlink(filepath.Join(base, "real"), link); err != nil {
		t.Skipf("symlinks are unavailable here: %v", err)
	}

	scanRoot := filepath.Join(link, "stacks")
	env := map[string]string{
		"SCAN_ROOT":              scanRoot,
		"CAESIUM_PARTITION_JSON": `{"key":"a","root":"app-web"}`,
	}
	got, err := resolveRoot(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("a stack under a symlinked SCAN_ROOT was refused: %v", err)
	}
	// The mounted path, not the resolved one: the runner operates on the tree as
	// the manifest mounted it.
	if got != filepath.Join(scanRoot, "app-web") {
		t.Fatalf("resolveRoot = %q, want the mounted path %q", got, filepath.Join(scanRoot, "app-web"))
	}

	// And a partition whose directory does not exist yet still resolves
	// lexically rather than failing on EvalSymlinks.
	env["CAESIUM_PARTITION_JSON"] = `{"key":"a","root":"not-created-yet"}`
	if _, err := resolveRoot(func(k string) string { return env[k] }); err != nil {
		t.Fatalf("an absent stack directory was refused before terraform could report it: %v", err)
	}
}

func TestLoadConfigDefaultsTheArtifactAndDataDirectories(t *testing.T) {
	env := map[string]string{"STACK_ROOT": "/src/stacks/network", "TF_CLI_PATH": "/usr/local/bin/terraform"}
	cfg, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.ArtifactDir != "/src/stacks/network/.caesium" {
		t.Fatalf("ArtifactDir = %q", cfg.ArtifactDir)
	}
	// Terraform's data directory must not land beside the configuration: the
	// discover role fingerprints that directory and init writes into this one.
	if cfg.DataDir != "/src/stacks/network/.caesium/tfdata" {
		t.Fatalf("DataDir = %q", cfg.DataDir)
	}
	if cfg.Workspace != "default" {
		t.Fatalf("Workspace = %q", cfg.Workspace)
	}

	env["BACKEND_CONFIG"] = "path=/state/network.tfstate"
	cfg, err = loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if len(cfg.BackendConfig) != 1 || cfg.BackendConfig[0] != "path=/state/network.tfstate" {
		t.Fatalf("BackendConfig = %v", cfg.BackendConfig)
	}

	env["BACKEND_CONFIG"] = "not-a-setting"
	if _, err := loadConfig(func(k string) string { return env[k] }); err == nil {
		t.Fatal("loadConfig accepted a malformed BACKEND_CONFIG")
	}
}

func TestLoadConfigDerivesCLIConfigFileFromCacheKey(t *testing.T) {
	env := map[string]string{"STACK_ROOT": "/src/stacks/network", "TF_CLI_PATH": "/usr/local/bin/terraform"}
	cfg, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.CLIConfigFile != "" {
		t.Fatalf("CLIConfigFile = %q (unset CACHE_KEY must leave TF_CLI_CONFIG_FILE to the manifest)", cfg.CLIConfigFile)
	}

	env["CACHE_KEY"] = "deploy"
	cfg, err = loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	want := tf.CLIConfigFile(tf.DefaultCacheDir, "deploy")
	if cfg.CLIConfigFile != want {
		t.Fatalf("CLIConfigFile = %q, want %q", cfg.CLIConfigFile, want)
	}

	env["TF_CLI_CONFIG_FILE"] = want
	cfg, err = loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("matching TF_CLI_CONFIG_FILE should be accepted: %v", err)
	}
	if cfg.CLIConfigFile != want {
		t.Fatalf("CLIConfigFile = %q", cfg.CLIConfigFile)
	}

	env["TF_CLI_CONFIG_FILE"] = "/cache/terraformrc"
	if _, err := loadConfig(func(k string) string { return env[k] }); err == nil {
		t.Fatal("loadConfig accepted CACHE_KEY and TF_CLI_CONFIG_FILE pointing at different files")
	}

	env["TF_CLI_CONFIG_FILE"] = want
	env["CACHE_DIR"] = "relative"
	if _, err := loadConfig(func(k string) string { return env[k] }); err == nil {
		t.Fatal("loadConfig accepted a relative CACHE_DIR with CACHE_KEY set")
	}

	delete(env, "CACHE_DIR")
	env["CACHE_KEY"] = "../escape"
	if _, err := loadConfig(func(k string) string { return env[k] }); err == nil {
		t.Fatal("loadConfig accepted a path-like CACHE_KEY")
	}
}

func TestPinCLIConfigExportsTheKeyedPath(t *testing.T) {
	t.Setenv("TF_CLI_CONFIG_FILE", "sentinel")
	os.Unsetenv("TF_CLI_CONFIG_FILE")

	cache := t.TempDir()
	path := tf.CLIConfigFile(cache, "deploy")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(tf.TerraformRC("/cache/providers/abc")), 0o644); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	if err := pinCLIConfig(config{CLIConfigFile: path}, &log); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("TF_CLI_CONFIG_FILE"); got != path {
		t.Fatalf("TF_CLI_CONFIG_FILE = %q, want %q", got, path)
	}
	if !strings.Contains(log.String(), path) {
		t.Fatalf("the selected keyed config was not logged: %q", log.String())
	}

	t.Setenv("TF_CLI_CONFIG_FILE", "/already/set")
	if err := pinCLIConfig(config{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("TF_CLI_CONFIG_FILE"); got != "/already/set" {
		t.Fatalf("an unkeyed runner overwrote TF_CLI_CONFIG_FILE: %q", got)
	}
}

func TestPinCLIConfigRejectsMissingAndAliasedKeyedFiles(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		path := tf.CLIConfigFile(t.TempDir(), "deploy")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := pinCLIConfig(config{CLIConfigFile: path}, io.Discard); err == nil || !strings.Contains(err.Error(), "matching tf-warm") {
			t.Fatalf("pinCLIConfig accepted a slot that was never warmed: %v", err)
		}
	})

	t.Run("symlinked slot", func(t *testing.T) {
		cache := t.TempDir()
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, tf.TerraformRCName), []byte("outside"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(cache, "deploy")); err != nil {
			t.Skipf("symlinks are unavailable here: %v", err)
		}
		path := tf.CLIConfigFile(cache, "deploy")
		if err := pinCLIConfig(config{CLIConfigFile: path}, io.Discard); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("pinCLIConfig followed a slot alias: %v", err)
		}
	})

	t.Run("symlinked terraformrc", func(t *testing.T) {
		cache := t.TempDir()
		path := tf.CLIConfigFile(cache, "deploy")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "outside-terraformrc")
		if err := os.WriteFile(target, []byte("outside"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Skipf("symlinks are unavailable here: %v", err)
		}
		if err := pinCLIConfig(config{CLIConfigFile: path}, io.Discard); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("pinCLIConfig followed a terraformrc alias: %v", err)
		}
	})
}

func TestSubcommandsCoverEveryDocumentedPhase(t *testing.T) {
	for _, name := range []string{"tf-plan", "tf-apply", "tf-drift"} {
		if _, ok := subcommands[name]; !ok {
			t.Fatalf("subcommand %q is missing", name)
		}
	}
	if len(subcommands) != 3 {
		t.Fatalf("subcommands = %v", subcommandNames())
	}
}

// ---------------------------------------------------------------------------
// Fix round 1
// ---------------------------------------------------------------------------

// I2. "Are there changes?" must be decided ONCE, by Terraform. The counts are a
// summary for people; if they are also the thing that decides whether apply
// invokes Terraform, then the day Terraform introduces an action set
// actionLabel does not recognise, a plan Terraform called non-empty reaches an
// apply that reads all zeros and does nothing — and the run is green.
func TestApplyTrustsTerraformsChangeAnswerOverTheCounts(t *testing.T) {
	cfg := newStack(t)
	cfg, planLines := planForApply(t, cfg, "plan-offline", "tf-plan")
	values := outputs(t, planLines)
	summary, err := tf.DecodeSummary(values["proposal_summary"])
	if err != nil {
		t.Fatal(err)
	}
	if summary.Changes == nil || !*summary.Changes {
		t.Fatalf("tf-plan did not record Terraform's own change answer: %+v", summary)
	}

	// Simulate the future action set: Terraform says there are changes, the
	// counts say nothing was recognised.
	blind := tf.Summary{Resources: []tf.ResourceChange{}}.WithChanges(true)
	encoded, err := blind.Encode()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAESIUM_OUTPUT_PLAN_OFFLINE_PROPOSAL_SUMMARY", encoded)

	_, log, err := emitWithLog(t, runApply, cfg)
	if err != nil {
		t.Fatalf("tf-apply: %v", err)
	}
	if strings.Contains(log, "not invoking terraform apply") {
		t.Fatalf("apply skipped a plan Terraform called non-empty — a green run that deployed nothing:\n%s", log)
	}
	if _, err := os.Stat(filepath.Join(cfg.Root, "terraform.tfstate")); err != nil {
		t.Fatalf("apply did not run: %v", err)
	}
}

// A proposal written before the field existed decodes as nil and must fall back
// to the counts, not decode as false and skip an apply that should run.
func TestSummaryWithoutTheChangesFieldFallsBackToTheCounts(t *testing.T) {
	summary, err := tf.DecodeSummary(`{"add":1,"change":0,"destroy":0,"replace":0,"import":0,"outputs":0,"resources":[]}`)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Changes != nil {
		t.Fatalf("Changes should be absent, got %v", *summary.Changes)
	}
	if !summary.HasChanges() {
		t.Fatal("a legacy proposal with a non-zero count reported no changes")
	}
}

// I3. A stack that STOPS having publishable outputs must still publish a row.
// Emitting nothing makes a vanished VALUE indistinguishable from a vanished
// STACK: the consumer's TF_VAR_ disappears, an undeclared TF_VAR_ is silently
// ignored by Terraform, and the consumer plans against a default — green.
func TestApplyPublishesARowEvenWhenEveryOutputIsSensitive(t *testing.T) {
	cfg := newStack(t)
	allSensitive := `terraform {
  required_version = ">= 1.10.0"
  backend "local" {
    path = "terraform.tfstate"
  }
}

resource "terraform_data" "canary" {
  input = "hello"
}

output "token" {
  value     = "` + sensitiveCanary + `"
  sensitive = true
}
`
	if err := os.WriteFile(filepath.Join(cfg.Root, "main.tf"), []byte(allSensitive), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, _ = planForApply(t, cfg, "plan-offline", "tf-plan")

	lines, err := emit(t, runApply, cfg)
	if err != nil {
		t.Fatalf("tf-apply: %v", err)
	}
	values := outputs(t, lines)
	if values == nil {
		t.Fatal("tf-apply published no output row at all; a vanished value is now indistinguishable from a vanished stack")
	}
	if values["caesium_outputs_published"] != "0" {
		t.Fatalf("the published-count sentinel is wrong: %v", values)
	}
	if strings.Contains(strings.Join(lines, "\n"), sensitiveCanary) {
		t.Fatal("the sensitive value was published")
	}
}

// Mixed-case Terraform output names used to be refused because the env fold
// was lossy. The server-generated name index makes the round-trip exact, so
// apply publishes the original keys plus an index-required sentinel and
// IMPORT_OUTPUTS_FROM restores TF_VAR_vpcId — not TF_VAR_vpcid. An ordinary
// output named caesium_output_names remains application data throughout.
func TestApplyPublishesCamelCaseOutputAndNameIndex(t *testing.T) {
	cfg := newStack(t)
	mangled := `terraform {
  required_version = ">= 1.10.0"
  backend "local" {
    path = "terraform.tfstate"
  }
}

resource "terraform_data" "canary" {
  input = "hello"
}

output "vpcId" {
  value = "vpc-1"
}

output "db-url" {
  value = "postgres://db"
}

output "caesium_output_names" {
  value = "application-value"
}
`
	if err := os.WriteFile(filepath.Join(cfg.Root, "main.tf"), []byte(mangled), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, _ = planForApply(t, cfg, "plan-offline", "tf-plan")

	lines, err := emit(t, runApply, cfg)
	if err != nil {
		t.Fatalf("tf-apply refused names the index recovers: %v", err)
	}
	values := outputs(t, lines)
	if values["vpcId"] != "vpc-1" {
		t.Fatalf("vpcId = %q", values["vpcId"])
	}
	if values["db-url"] != "postgres://db" {
		t.Fatalf("db-url = %q", values["db-url"])
	}
	if values["caesium_output_names"] != "application-value" {
		t.Fatalf("caesium_output_names = %q", values["caesium_output_names"])
	}
	if values["caesium_outputs_published"] != "3" {
		t.Fatalf("caesium_outputs_published = %q (protocol sentinels are not stack outputs)", values["caesium_outputs_published"])
	}
	if values[tf.OutputNamesIndexRequiredKey] != "1" {
		t.Fatalf("%s = %q", tf.OutputNamesIndexRequiredKey, values[tf.OutputNamesIndexRequiredKey])
	}

	// The published row, injected through Caesium's generated dedicated index,
	// must import every application output under its original name.
	t.Setenv("TF_VAR_vpcId", "")
	t.Setenv("TF_VAR_db-url", "")
	t.Setenv("TF_VAR_caesium_output_names", "")
	t.Setenv("TF_VAR_vpcid", "")
	t.Setenv("TF_VAR_db_url", "")
	environ := applyOutputsEnviron(t, "apply-offline", values)
	names, err := exportImportedOutputs([]string{"apply-offline"}, environ, io.Discard)
	if err != nil {
		t.Fatalf("exportImportedOutputs: %v", err)
	}
	if strings.Join(names, ",") != "caesium_output_names,db-url,vpcId" {
		t.Fatalf("exported %v, want caesium_output_names,db-url,vpcId", names)
	}
	if os.Getenv("TF_VAR_vpcId") != "vpc-1" {
		t.Fatalf("TF_VAR_vpcId = %q", os.Getenv("TF_VAR_vpcId"))
	}
	if os.Getenv("TF_VAR_db-url") != "postgres://db" {
		t.Fatalf("TF_VAR_db-url = %q", os.Getenv("TF_VAR_db-url"))
	}
	if os.Getenv("TF_VAR_caesium_output_names") != "application-value" {
		t.Fatalf("TF_VAR_caesium_output_names = %q", os.Getenv("TF_VAR_caesium_output_names"))
	}
	if os.Getenv("TF_VAR_vpcid") != "" || os.Getenv("TF_VAR_db_url") != "" {
		t.Fatal("the lossy lowercase recovery ran even though the index was present")
	}
}

// Two names that fold onto one env suffix still cannot be published: the index
// cannot split one variable into two. And that refusal still happens BEFORE
// terraform apply mutates anything.
func TestApplyFailsClosedOnFoldingOutputNameCollision(t *testing.T) {
	cfg := newStack(t)
	colliding := `terraform {
  required_version = ">= 1.10.0"
  backend "local" {
    path = "terraform.tfstate"
  }
}

resource "terraform_data" "canary" {
  input = "hello"
}

output "vpc-id" {
  value = "from-dash"
}

output "vpc_id" {
  value = "from-underscore"
}
`
	if err := os.WriteFile(filepath.Join(cfg.Root, "main.tf"), []byte(colliding), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, _ = planForApply(t, cfg, "plan-offline", "tf-plan")

	lines, log, err := emitWithLog(t, runApply, cfg)
	if err == nil {
		t.Fatal("tf-apply published two outputs that fold onto one env var")
	}
	if !strings.Contains(err.Error(), "VPC_ID") {
		t.Fatalf("the failure does not name the folded suffix: %v", err)
	}
	if len(lines) != 0 {
		t.Fatalf("a refused apply emitted markers: %v", lines)
	}
	if strings.Contains(log, "Apply complete") {
		t.Fatalf("the stack was applied before its output names were checked:\n%s", log)
	}
	if _, err := os.Stat(filepath.Join(cfg.Root, "terraform.tfstate")); !os.IsNotExist(err) {
		t.Fatalf("terraform apply ran and wrote state (%v); the check came too late", err)
	}
}

func TestApplyReportsHowManyOutputsItPublished(t *testing.T) {
	cfg := newStack(t)
	cfg, _ = planForApply(t, cfg, "plan-offline", "tf-plan")

	lines, err := emit(t, runApply, cfg)
	if err != nil {
		t.Fatalf("tf-apply: %v", err)
	}
	// greeting + structured, with token withheld.
	if got := outputs(t, lines)["caesium_outputs_published"]; got != "2" {
		t.Fatalf("caesium_outputs_published = %q, want 2", got)
	}
}

// I4. The environment prefix of one step can contain another's, and a silent
// last-write-wins on a collision resolves a real ambiguity by os.Environ()
// ordering — an implementation detail of whichever engine formatted it.
func TestImportedOutputsAreStepExactAndFailClosedOnAmbiguity(t *testing.T) {
	t.Run("nested step prefixes are refused", func(t *testing.T) {
		_, err := exportImportedOutputs([]string{"apply-network", "apply-network-2"},
			[]string{"CAESIUM_OUTPUT_APPLY_NETWORK_2_VPC_ID=vpc-1"}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "cannot be told apart") {
			t.Fatalf("want a nested-prefix refusal, got %v", err)
		}
	})

	t.Run("colliding variable names are refused", func(t *testing.T) {
		_, err := exportImportedOutputs([]string{"apply-network", "apply-account"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_REGION=us-east-1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=1",
			"CAESIUM_OUTPUT_APPLY_ACCOUNT_REGION=eu-west-1",
			"CAESIUM_OUTPUT_APPLY_ACCOUNT_CAESIUM_OUTPUTS_PUBLISHED=1",
		}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "TF_VAR_region") {
			t.Fatalf("want a collision refusal naming the variable, got %v", err)
		}
	})

	t.Run("a legitimate output named foo_digest is not swallowed", func(t *testing.T) {
		t.Setenv("TF_VAR_content_digest", "")
		t.Setenv("TF_VAR_plan", "")
		names, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=2",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CONTENT_DIGEST=sha256:abc",
			"CAESIUM_OUTPUT_APPLY_NETWORK_PLAN=/src/tf.plan",
			"CAESIUM_OUTPUT_APPLY_NETWORK_PLAN_DIGEST=sha256:def",
		}, io.Discard)
		if err != nil {
			t.Fatalf("exportImportedOutputs: %v", err)
		}
		if strings.Join(names, ",") != "content_digest,plan" {
			t.Fatalf("exported %v; a real output named *_digest must survive while an output reference's companion is skipped", names)
		}
	})

	t.Run("every export is logged with its source", func(t *testing.T) {
		t.Setenv("TF_VAR_vpc_id", "")
		var log bytes.Buffer
		if _, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_VPC_ID=vpc-9",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=1",
		}, &log); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(log.String(), "TF_VAR_vpc_id <- CAESIUM_OUTPUT_APPLY_NETWORK_VPC_ID") {
			t.Fatalf("the export was not logged; a mis-named variable would be invisible: %q", log.String())
		}
	})

	// The step-exact half. `apply-network-extra`'s environment keys all begin
	// with `apply-network`'s prefix, and `extra_foo` is a perfectly good
	// Terraform identifier, so prefix matching imports a sibling's outputs into
	// this stack silently — the manifest never named that step. Every tf-apply
	// publishes the count sentinel, which is what makes the sibling's own prefix
	// recoverable and the match exact.
	t.Run("an unnamed sibling step's outputs are not imported", func(t *testing.T) {
		t.Setenv("TF_VAR_vpc_id", "")
		t.Setenv("TF_VAR_extra_foo", "")
		names, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_VPC_ID=vpc-1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_EXTRA_FOO=leaked",
			"CAESIUM_OUTPUT_APPLY_NETWORK_EXTRA_CAESIUM_OUTPUTS_PUBLISHED=1",
		}, io.Discard)
		if err != nil {
			t.Fatalf("exportImportedOutputs: %v", err)
		}
		if strings.Join(names, ",") != "vpc_id" {
			t.Fatalf("exported %v; apply-network-extra's outputs belong to a step the manifest never named", names)
		}
		if os.Getenv("TF_VAR_extra_foo") == "leaked" {
			t.Fatal("a sibling step's output reached this stack as a Terraform variable")
		}
	})

	// NC1. Every tf-apply publishes the sentinel, so importing from two upstream
	// applies — the diamond form the contract explicitly allows — used to
	// collide with itself on a key the operator never wrote.
	t.Run("the reserved sentinel never becomes a variable", func(t *testing.T) {
		t.Setenv("TF_VAR_vpc_id", "")
		t.Setenv("TF_VAR_account_id", "")
		t.Setenv("TF_VAR_caesium_outputs_published", "")
		names, err := exportImportedOutputs([]string{"apply-network", "apply-account"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_VPC_ID=vpc-1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=2",
			"CAESIUM_OUTPUT_APPLY_ACCOUNT_ACCOUNT_ID=acct-1",
			"CAESIUM_OUTPUT_APPLY_ACCOUNT_CAESIUM_OUTPUTS_PUBLISHED=2",
		}, io.Discard)
		if err != nil {
			t.Fatalf("importing from two upstream applies must work; got %v", err)
		}
		if strings.Join(names, ",") != "account_id,vpc_id" {
			t.Fatalf("exported %v", names)
		}
		if got := os.Getenv("TF_VAR_caesium_outputs_published"); got != "" {
			t.Fatalf("the protocol sentinel was exported as a Terraform variable (%q)", got)
		}
	})

	t.Run("caesium_output_names is an ordinary variable", func(t *testing.T) {
		t.Setenv("TF_VAR_caesium_output_names", "")
		names, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUT_NAMES=application-value",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=1",
		}, io.Discard)
		if err != nil {
			t.Fatalf("ordinary caesium_output_names output was refused: %v", err)
		}
		if strings.Join(names, ",") != "caesium_output_names" {
			t.Fatalf("exported %v", names)
		}
		if got := os.Getenv("TF_VAR_caesium_output_names"); got != "application-value" {
			t.Fatalf("TF_VAR_caesium_output_names = %q", got)
		}
	})
}

// Dashed, dotted and mixed-case output names round-trip through the folded env
// key plus the JSON name index to TF_VAR_<original>. Without the index the
// historical lowercase recovery still applies, so a snake_case producer that
// never emitted one keeps working.
func TestImportedOutputsRoundTripOriginalNames(t *testing.T) {
	t.Run("mixed case and dashes restore the original TF_VAR_", func(t *testing.T) {
		t.Setenv("TF_VAR_vpcId", "")
		t.Setenv("TF_VAR_db-url", "")
		t.Setenv("TF_VAR_greeting", "")
		t.Setenv("TF_VAR_vpcid", "")
		t.Setenv("TF_VAR_db_url", "")
		names, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_VPCID=vpc-1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_DB_URL=postgres://db",
			"CAESIUM_OUTPUT_APPLY_NETWORK_GREETING=hello",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=3",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUT_NAME_INDEX_REQUIRED=1",
			tf.OutputNamesIndexEnv("apply-network") + `={"VPCID":"vpcId","DB_URL":"db-url","GREETING":"greeting","CAESIUM_OUTPUTS_PUBLISHED":"caesium_outputs_published","CAESIUM_OUTPUT_NAME_INDEX_REQUIRED":"caesium_output_name_index_required"}`,
		}, io.Discard)
		if err != nil {
			t.Fatalf("exportImportedOutputs: %v", err)
		}
		if strings.Join(names, ",") != "db-url,greeting,vpcId" {
			t.Fatalf("exported %v", names)
		}
		if os.Getenv("TF_VAR_vpcId") != "vpc-1" {
			t.Fatalf("TF_VAR_vpcId = %q", os.Getenv("TF_VAR_vpcId"))
		}
		if os.Getenv("TF_VAR_db-url") != "postgres://db" {
			t.Fatalf("TF_VAR_db-url = %q", os.Getenv("TF_VAR_db-url"))
		}
		if os.Getenv("TF_VAR_greeting") != "hello" {
			t.Fatalf("TF_VAR_greeting = %q", os.Getenv("TF_VAR_greeting"))
		}
		if os.Getenv("TF_VAR_vpcid") != "" || os.Getenv("TF_VAR_db_url") != "" {
			t.Fatal("lossy lowercase names were exported alongside the originals")
		}
	})

	t.Run("a dotted original name fails closed as not a Terraform variable", func(t *testing.T) {
		_, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_DOT_KEY=v",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUT_NAME_INDEX_REQUIRED=1",
			tf.OutputNamesIndexEnv("apply-network") + `={"DOT_KEY":"dot.key","CAESIUM_OUTPUTS_PUBLISHED":"caesium_outputs_published","CAESIUM_OUTPUT_NAME_INDEX_REQUIRED":"caesium_output_name_index_required"}`,
		}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "dot.key") {
			t.Fatalf("want a refusal naming the original dotted key, got %v", err)
		}
	})

	t.Run("without an index the suffix is still lowercased", func(t *testing.T) {
		t.Setenv("TF_VAR_vpc_id", "")
		names, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_VPC_ID=vpc-1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=1",
		}, io.Discard)
		if err != nil {
			t.Fatalf("exportImportedOutputs: %v", err)
		}
		if strings.Join(names, ",") != "vpc_id" {
			t.Fatalf("exported %v", names)
		}
	})

	t.Run("a folded JSON value is application data, never index metadata", func(t *testing.T) {
		t.Setenv("TF_VAR_vpc_id", "")
		t.Setenv("TF_VAR_caesium_output_names", "")
		names, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_VPC_ID=vpc-1",
			`CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUT_NAMES={"VPCID":"vpcId"}`,
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=2",
		}, io.Discard)
		if err != nil {
			t.Fatalf("exportImportedOutputs: %v", err)
		}
		if strings.Join(names, ",") != "caesium_output_names,vpc_id" {
			t.Fatalf("exported %v", names)
		}
		if os.Getenv("TF_VAR_vpc_id") != "vpc-1" {
			t.Fatalf("TF_VAR_vpc_id = %q", os.Getenv("TF_VAR_vpc_id"))
		}
		if os.Getenv("TF_VAR_caesium_output_names") != `{"VPCID":"vpcId"}` {
			t.Fatalf("TF_VAR_caesium_output_names = %q", os.Getenv("TF_VAR_caesium_output_names"))
		}
	})

	t.Run("a dedicated index preserves a folded user scalar too", func(t *testing.T) {
		t.Setenv("TF_VAR_vpcId", "")
		t.Setenv("TF_VAR_caesium_output_names", "")
		t.Setenv("TF_VAR_vpcid", "")
		names, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_VPCID=vpc-1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=2",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUT_NAMES=hello",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUT_NAME_INDEX_REQUIRED=1",
			tf.OutputNamesIndexEnv("apply-network") + `={"VPCID":"vpcId","CAESIUM_OUTPUT_NAMES":"caesium_output_names","CAESIUM_OUTPUTS_PUBLISHED":"caesium_outputs_published","CAESIUM_OUTPUT_NAME_INDEX_REQUIRED":"caesium_output_name_index_required"}`,
		}, io.Discard)
		if err != nil {
			t.Fatalf("exportImportedOutputs: %v", err)
		}
		if strings.Join(names, ",") != "caesium_output_names,vpcId" {
			t.Fatalf("exported %v", names)
		}
		if os.Getenv("TF_VAR_vpcId") != "vpc-1" {
			t.Fatalf("TF_VAR_vpcId = %q", os.Getenv("TF_VAR_vpcId"))
		}
		if os.Getenv("TF_VAR_caesium_output_names") != "hello" {
			t.Fatalf("TF_VAR_caesium_output_names = %q", os.Getenv("TF_VAR_caesium_output_names"))
		}
	})

	t.Run("a mixed-name producer may also carry an output reference", func(t *testing.T) {
		t.Setenv("TF_VAR_artifact", "")
		t.Setenv("TF_VAR_artifact_digest", "")
		t.Setenv("TF_VAR_vpcId", "")
		names, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_ARTIFACT=/state/result.bin",
			"CAESIUM_OUTPUT_APPLY_NETWORK_ARTIFACT_DIGEST=sha256:abc",
			"CAESIUM_OUTPUT_APPLY_NETWORK_VPCID=vpc-1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=2",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUT_NAME_INDEX_REQUIRED=1",
			tf.OutputNamesIndexEnv("apply-network") + `={"ARTIFACT":"artifact","VPCID":"vpcId","CAESIUM_OUTPUTS_PUBLISHED":"caesium_outputs_published","CAESIUM_OUTPUT_NAME_INDEX_REQUIRED":"caesium_output_name_index_required"}`,
		}, io.Discard)
		if err != nil {
			t.Fatalf("exportImportedOutputs: %v", err)
		}
		if strings.Join(names, ",") != "artifact,vpcId" {
			t.Fatalf("exported %v", names)
		}
		if os.Getenv("TF_VAR_artifact") != "/state/result.bin" || os.Getenv("TF_VAR_vpcId") != "vpc-1" {
			t.Fatalf("artifact=%q vpcId=%q", os.Getenv("TF_VAR_artifact"), os.Getenv("TF_VAR_vpcId"))
		}
		if os.Getenv("TF_VAR_artifact_digest") != "" {
			t.Fatal("the synthetic OutputRef digest was exported as application data")
		}
	})

	t.Run("an indexed real output ending in digest is not a synthetic companion", func(t *testing.T) {
		t.Setenv("TF_VAR_foo", "")
		t.Setenv("TF_VAR_foo_digest", "")
		t.Setenv("TF_VAR_vpcId", "")
		names, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_FOO=value",
			"CAESIUM_OUTPUT_APPLY_NETWORK_FOO_DIGEST=application-digest",
			"CAESIUM_OUTPUT_APPLY_NETWORK_VPCID=vpc-1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=3",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUT_NAME_INDEX_REQUIRED=1",
			tf.OutputNamesIndexEnv("apply-network") + `={"FOO":"foo","FOO_DIGEST":"foo_digest","VPCID":"vpcId","CAESIUM_OUTPUTS_PUBLISHED":"caesium_outputs_published","CAESIUM_OUTPUT_NAME_INDEX_REQUIRED":"caesium_output_name_index_required"}`,
		}, io.Discard)
		if err != nil {
			t.Fatalf("exportImportedOutputs: %v", err)
		}
		if strings.Join(names, ",") != "foo,foo_digest,vpcId" {
			t.Fatalf("exported %v", names)
		}
		if os.Getenv("TF_VAR_foo_digest") != "application-digest" {
			t.Fatalf("TF_VAR_foo_digest = %q", os.Getenv("TF_VAR_foo_digest"))
		}
	})

	t.Run("a partial index cannot hide a real digest output", func(t *testing.T) {
		_, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_FOO=value",
			"CAESIUM_OUTPUT_APPLY_NETWORK_FOO_DIGEST=application-digest",
			"CAESIUM_OUTPUT_APPLY_NETWORK_VPCID=vpc-1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=3",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUT_NAME_INDEX_REQUIRED=1",
			tf.OutputNamesIndexEnv("apply-network") + `={"FOO":"foo","VPCID":"vpcId","CAESIUM_OUTPUTS_PUBLISHED":"caesium_outputs_published","CAESIUM_OUTPUT_NAME_INDEX_REQUIRED":"caesium_output_name_index_required"}`,
		}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "reports 3 application output(s), but the index names 2") {
			t.Fatalf("want the published count to expose the omitted foo_digest mapping, got %v", err)
		}
	})

	t.Run("an old server carrying a required sentinel fails explicitly", func(t *testing.T) {
		t.Setenv("TF_VAR_vpcid", "")
		_, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_VPCID=vpc-1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUT_NAME_INDEX_REQUIRED=1",
		}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "too old or incompatible") {
			t.Fatalf("want an explicit old-server refusal, got %v", err)
		}
		if !strings.Contains(err.Error(), tf.OutputNamesIndexEnv("apply-network")) {
			t.Fatalf("the failure does not name the missing dedicated env: %v", err)
		}
		if os.Getenv("TF_VAR_vpcid") != "" {
			t.Fatal("the required mixed-case output was lowercased before the compatibility failure")
		}
	})
}

func TestImportedOutputNameIndexFailsClosedOnIntegrityErrors(t *testing.T) {
	prefix := []string{
		"CAESIUM_OUTPUT_APPLY_NETWORK_VPCID=vpc-1",
		"CAESIUM_OUTPUT_APPLY_NETWORK_GREETING=hello",
		"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=2",
		"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUT_NAME_INDEX_REQUIRED=1",
	}
	validProtocols := `"CAESIUM_OUTPUTS_PUBLISHED":"caesium_outputs_published","CAESIUM_OUTPUT_NAME_INDEX_REQUIRED":"caesium_output_name_index_required"`
	cases := map[string]struct {
		index string
		want  string
	}{
		"malformed JSON": {
			index: `not-json`,
			want:  "expected a JSON object",
		},
		"non-string value": {
			index: `{"VPCID":1,"GREETING":"greeting",` + validProtocols + `}`,
			want:  "not a string",
		},
		"duplicate suffix": {
			index: `{"VPCID":"vpcId","VPCID":"vpcId","GREETING":"greeting",` + validProtocols + `}`,
			want:  "appears more than once",
		},
		"duplicate target": {
			index: `{"VPCID":"greeting","GREETING":"greeting",` + validProtocols + `}`,
			want:  "targeted by both",
		},
		"arbitrary rename": {
			index: `{"VPCID":"db-url","GREETING":"greeting",` + validProtocols + `}`,
			want:  "folds to DB_URL",
		},
		"missing mapping": {
			index: `{"VPCID":"vpcId",` + validProtocols + `}`,
			want:  "GREETING is missing",
		},
		"extra mapping": {
			index: `{"VPCID":"vpcId","GREETING":"greeting","EXTRA":"extra",` + validProtocols + `}`,
			want:  "EXTRA has no transported output",
		},
		"renamed protocol key": {
			index: `{"VPCID":"vpcId","GREETING":"greeting","CAESIUM_OUTPUTS_PUBLISHED":"caesium-outputs-published","CAESIUM_OUTPUT_NAME_INDEX_REQUIRED":"caesium_output_name_index_required"}`,
			want:  "must map to",
		},
		"trailing JSON": {
			index: `{"VPCID":"vpcId","GREETING":"greeting",` + validProtocols + `} {}`,
			want:  "unexpected JSON value",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			environ := append([]string(nil), prefix...)
			environ = append(environ, tf.OutputNamesIndexEnv("apply-network")+"="+tc.index)
			_, err := exportImportedOutputs([]string{"apply-network"}, environ, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want integrity refusal containing %q, got %v", tc.want, err)
			}
		})
	}

	t.Run("invalid required sentinel", func(t *testing.T) {
		_, err := exportImportedOutputs([]string{"apply-network"}, []string{
			"CAESIUM_OUTPUT_APPLY_NETWORK_VPC_ID=vpc-1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=1",
			"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUT_NAME_INDEX_REQUIRED=true",
		}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "invalid protocol sentinel") {
			t.Fatalf("want invalid-sentinel refusal, got %v", err)
		}
	})

	for _, value := range []string{"not-a-number", "-1"} {
		t.Run("invalid published count "+value, func(t *testing.T) {
			_, err := exportImportedOutputs([]string{"apply-network"}, []string{
				"CAESIUM_OUTPUT_APPLY_NETWORK_VPC_ID=vpc-1",
				"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=" + value,
			}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "want a non-negative integer") {
				t.Fatalf("want invalid-count refusal, got %v", err)
			}
		})
	}
}

// A named producer that is simply not there used to import zero variables and
// return success. Terraform then accepted its variables' defaults and the stack
// deployed green against cross-stack inputs nobody supplied — the §8 failure
// reached by a spelling mistake.
func TestImportedOutputsFailClosedOnAnAbsentProducer(t *testing.T) {
	upstream := []string{
		"CAESIUM_OUTPUT_APPLY_NETWORK_VPC_ID=vpc-1",
		"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=1",
	}

	t.Run("a step that is not there", func(t *testing.T) {
		_, err := exportImportedOutputs([]string{"apply-storage"}, upstream, io.Discard)
		if err == nil {
			t.Fatal("importing from a step that published nothing succeeded")
		}
		// The message has to name the step, or the operator is left comparing a
		// manifest against an environment they cannot see.
		if !strings.Contains(err.Error(), `"apply-storage"`) {
			t.Fatalf("the failure does not name the missing step: %v", err)
		}
	})

	t.Run("one present, one absent", func(t *testing.T) {
		_, err := exportImportedOutputs([]string{"apply-network", "apply-account"}, upstream, io.Discard)
		if err == nil {
			t.Fatal("a partially satisfied import succeeded")
		}
		if !strings.Contains(err.Error(), `"apply-account"`) {
			t.Fatalf("the failure does not name the absent step: %v", err)
		}
		if strings.Contains(err.Error(), `"apply-network"`) {
			t.Fatalf("the failure names a step that WAS present: %v", err)
		}
	})

	// A producer whose outputs were all withheld as sensitive still publishes
	// the sentinel, so it must not be read as absent. This is why presence is
	// decided by the sentinel rather than by "has any key with this prefix".
	t.Run("a producer with nothing publishable is still present", func(t *testing.T) {
		names, err := exportImportedOutputs([]string{"apply-network"},
			[]string{"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED=0"}, io.Discard)
		if err != nil {
			t.Fatalf("a producer that withheld every output was read as absent: %v", err)
		}
		if len(names) != 0 {
			t.Fatalf("exported %v from a producer with no publishable outputs", names)
		}
	})

	// No IMPORT_OUTPUTS_FROM at all is not an import of nothing — it is a stack
	// with no cross-stack inputs, which is the majority of them.
	t.Run("no import is not a missing producer", func(t *testing.T) {
		if _, err := exportImportedOutputs(nil, nil, io.Discard); err != nil {
			t.Fatalf("a stack that imports nothing was refused: %v", err)
		}
	})
}

// discoverStepPrefixes is what makes the match step-exact; it has to recover a
// step's prefix from the sentinel and leave a step that publishes no sentinel
// alone rather than inventing a boundary.
func TestDiscoverStepPrefixesRecoversStepsFromTheSentinel(t *testing.T) {
	present := map[string]struct{}{
		"CAESIUM_OUTPUT_APPLY_NETWORK_CAESIUM_OUTPUTS_PUBLISHED":       {},
		"CAESIUM_OUTPUT_APPLY_NETWORK_VPC_ID":                          {},
		"CAESIUM_OUTPUT_APPLY_NETWORK_EXTRA_CAESIUM_OUTPUTS_PUBLISHED": {},
		"CAESIUM_OUTPUT_CHECKOUT_COMMIT":                               {},
		"PATH":                                                         {},
	}
	got := discoverStepPrefixes(present, map[string]string{"CAESIUM_OUTPUT_DISCOVER_NETWORK_": "discover-network"})

	for _, want := range []string{
		"CAESIUM_OUTPUT_APPLY_NETWORK_",
		"CAESIUM_OUTPUT_APPLY_NETWORK_EXTRA_",
		"CAESIUM_OUTPUT_DISCOVER_NETWORK_",
	} {
		if _, ok := got[want]; !ok {
			t.Fatalf("did not discover %s (got %v)", want, got)
		}
	}
	// checkout publishes no sentinel, so its boundary is not recoverable and
	// must not be guessed at.
	if _, ok := got["CAESIUM_OUTPUT_CHECKOUT_"]; ok {
		t.Fatalf("invented a step boundary for a producer with no sentinel: %v", got)
	}

	owner, ok := longestOwner(got, "CAESIUM_OUTPUT_APPLY_NETWORK_EXTRA_FOO")
	if !ok || owner != "CAESIUM_OUTPUT_APPLY_NETWORK_EXTRA_" {
		t.Fatalf("longestOwner = %q, %v; the longer step must win", owner, ok)
	}
}

func TestPartitionStateDir(t *testing.T) {
	env := map[string]string{"TF_CLI_PATH": "terraform", "PARTITION_STATE_DIR": "/state", "SCAN_ROOT": t.TempDir(), "CAESIUM_PARTITION_JSON": `{"key":"../a,b","root":"stack"}`}
	get := func(k string) string { return env[k] }
	first, err := loadConfig(get)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("../a,b"))
	unit := filepath.Join("/state", hex.EncodeToString(sum[:]))
	if first.ArtifactDir != filepath.Join(unit, "artifacts") || first.DataDir != filepath.Join(unit, "artifacts", "tfdata") || len(first.BackendConfig) != 1 || first.BackendConfig[0] != "path="+filepath.Join(unit, "terraform.tfstate") {
		t.Fatalf("unexpected layout: %+v", first)
	}
	env["CAESIUM_PARTITION_JSON"] = `{"key":"../a,b","root":"stack","fingerprint":"changed"}`
	second, err := loadConfig(get)
	if err != nil || first.ArtifactDir != second.ArtifactDir {
		t.Fatalf("backend changed on edit: %+v %v", second, err)
	}
	env["CAESIUM_PARTITION_JSON"] = `{"key":"b","root":"stack"}`
	other, err := loadConfig(get)
	if err != nil || first.ArtifactDir == other.ArtifactDir || first.DataDir == other.DataDir || first.BackendConfig[0] == other.BackendConfig[0] {
		t.Fatalf("shared paths: %+v %v", other, err)
	}
	for _, k := range []string{"STACK_ROOT", "TF_WORKSPACE", "BACKEND_CONFIG", "TF_DATA_DIR", "ARTIFACT_DIR", "PARTITION_STATE_DIR"} {
		env[k] = "shared"
		if _, err := loadConfig(get); err == nil {
			t.Errorf("accepted conflicting %s", k)
		}
		delete(env, k)
	}
}

func TestVerifyPartitionBackend(t *testing.T) {
	cfg := config{DataDir: t.TempDir(), PartitionStatePath: "/state/unit/terraform.tfstate"}
	if verifyPartitionBackend(cfg) == nil {
		t.Fatal("missing backend accepted")
	}
	for _, tc := range []struct {
		input string
		valid bool
	}{
		{`{}`, false},
		{`{"backend":{"type":"local","config":{"path":"shared.tfstate"}}}`, false},
		{`{"backend":{"type":"remote","config":{"path":"/state/unit/terraform.tfstate"}}}`, false},
		{`{"backend":{"type":"local","config":{"path":"/state/unit/terraform.tfstate"}}}`, true},
	} {
		if err := os.WriteFile(filepath.Join(cfg.DataDir, "terraform.tfstate"), []byte(tc.input), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := verifyPartitionBackend(cfg); (err == nil) != tc.valid {
			t.Errorf("metadata %s: %v", tc.input, err)
		}
	}
}

func TestPartitionStateRejectsImplicitBackend(t *testing.T) {
	cfg := newStack(t)
	cfg.PartitionStatePath = filepath.Join(t.TempDir(), "terraform.tfstate")
	cfg.BackendConfig = []string{"path=" + cfg.PartitionStatePath}
	if err := os.WriteFile(filepath.Join(cfg.Root, "main.tf"), []byte("resource \"terraform_data\" \"example\" {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lines, err := emit(t, runPlan, cfg)
	if err == nil || len(lines) != 0 {
		t.Fatalf("expected refusal before proposal, got %v (%v)", lines, err)
	}
}

func TestPartitionArtifactDirPreservesBackend(t *testing.T) {
	env := map[string]string{
		"TF_CLI_PATH": "terraform", "SCAN_ROOT": t.TempDir(),
		"PARTITION_ARTIFACT_DIR": "/work", "CAESIUM_PARTITION_JSON": `{"key":"../plant","root":"plant"}`,
		"TF_WORKSPACE": "prod", "BACKEND_CONFIG": "bucket=shared,key=plant",
	}
	get := func(k string) string { return env[k] }
	cfg, err := loadConfig(get)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("../plant"))
	dir := filepath.Join("/work", hex.EncodeToString(sum[:]), "artifacts")
	if cfg.ArtifactDir != dir || cfg.DataDir != filepath.Join(dir, "tfdata") || cfg.Workspace != "prod" || cfg.PartitionStatePath != "" || strings.Join(cfg.BackendConfig, ",") != env["BACKEND_CONFIG"] {
		t.Fatalf("unexpected partition configuration: %+v", cfg)
	}
	delete(env, "BACKEND_CONFIG")
	delete(env, "TF_WORKSPACE")
	for _, k := range []string{"STACK_ROOT", "ARTIFACT_DIR", "TF_DATA_DIR", "PARTITION_STATE_DIR", "PARTITION_ARTIFACT_DIR"} {
		env[k] = "/shared"
		if k == "PARTITION_ARTIFACT_DIR" {
			env[k] = "relative"
		}
		if _, err := loadConfig(get); err == nil {
			t.Errorf("accepted conflicting %s", k)
		}
		delete(env, k)
	}
}

func TestPartitionArtifactDirRejectsForeignPlan(t *testing.T) {
	stack := newStack(t)
	env := map[string]string{"TF_CLI_PATH": stack.ExecPath, "SCAN_ROOT": filepath.Dir(stack.Root),
		"PARTITION_ARTIFACT_DIR": t.TempDir(), "BACKEND_CONFIG": "path=" + filepath.Join(t.TempDir(), "custom.tfstate")}
	unit := func(key string) config {
		env["CAESIUM_PARTITION_JSON"] = `{"key":"` + key + `","root":"stack"}`
		cfg, err := loadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	first, _ := planForApply(t, unit("a"), "plan", "tf-plan")
	other := unit("b")
	other.PlanStep = first.PlanStep
	if lines, err := emit(t, runApply, other); err == nil || !strings.Contains(err.Error(), "outside the selected partition") || len(lines) != 0 {
		t.Fatalf("foreign apply: %v, %v", lines, err)
	}
	if _, err := emit(t, runApply, first); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(strings.TrimPrefix(env["BACKEND_CONFIG"], "path=")); err != nil {
		t.Fatal(err)
	}
}

func TestStateLockFlags(t *testing.T) {
	for _, tc := range []struct {
		name, lock, timeout, wantLock, planTimeout, applyTimeout string
	}{
		{"defaults", "", "", "true", "0s", ""},
		{"wait", "", "2m", "true", "2m", "2m"},
		{"disabled", "false", "45s", "false", "45s", "45s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stack := newStack(t)
			dir := t.TempDir()
			trace := filepath.Join(dir, "args")
			wrapper := filepath.Join(dir, "terraform")
			t.Setenv("REAL_TERRAFORM", stack.ExecPath)
			t.Setenv("LOCK_TRACE", trace)
			// Record the final argv after terraform-exec has added its defaults.
			const script = `#!/bin/sh
case "$1" in
  plan|apply)
    printf '%s' "$1" >> "$LOCK_TRACE"
    for arg do
      case "$arg" in
        -lock=*|-lock-timeout=*) printf ' %s' "$arg" >> "$LOCK_TRACE" ;;
      esac
    done
    echo >> "$LOCK_TRACE"
    ;;
esac
exec "$REAL_TERRAFORM" "$@"
`
			if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"STACK_ROOT": stack.Root, "TF_CLI_PATH": wrapper, "TF_LOCK": tc.lock, "TF_LOCK_TIMEOUT": tc.timeout}
			cfg, err := loadConfig(func(k string) string { return env[k] })
			if err != nil {
				t.Fatal(err)
			}
			apply, _ := planForApply(t, cfg, "plan", "tf-plan")
			if _, err := emit(t, runApply, apply); err != nil {
				t.Fatal(err)
			}
			if _, err := emit(t, runDrift, cfg); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			want := func(command, timeout string) string {
				if timeout != "" {
					command += " -lock-timeout=" + timeout
				}
				return command + " -lock=" + tc.wantLock + "\n"
			}
			plan := want("plan", tc.planTimeout)
			if string(got) != plan+want("apply", tc.applyTimeout)+plan {
				t.Fatalf("unexpected state lock arguments:\n%s", got)
			}
		})
	}
}

func TestInvalidStateLockSettings(t *testing.T) {
	for _, tc := range []struct{ key, value string }{
		{"TF_LOCK", "maybe"}, {"TF_LOCK_TIMEOUT", "-1s"}, {"TF_LOCK_TIMEOUT", "30"},
	} {
		env := map[string]string{"STACK_ROOT": t.TempDir(), "TF_CLI_PATH": "terraform", tc.key: tc.value}
		if _, err := loadConfig(func(k string) string { return env[k] }); err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%s=%q: got %v", tc.key, tc.value, err)
		}
	}
}

//go:build integration

package test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/containers/podman/v5/pkg/bindings"
	podmanvolumes "github.com/containers/podman/v5/pkg/bindings/volumes"
)

// The Terraform end-to-end gate (design §9 #1–#6, #9, #11).
//
// Everything else in this stream is a unit test on a role binary. This file is
// the only place the whole pattern is exercised the way an operator would meet
// it: a real job manifest, a real Caesium server, real containers, real
// Terraform, real state — and assertions about which steps RE-RAN.
//
// That last part is the point. "Green CI" for a change-gated deploy system is
// worthless if the gate never gates: a run in which every stack re-applies is
// green, and so is a run in which none of them do. The scenarios below assert
// the exact partition of {re-ran, cached, skipped} after each edit, and their
// failure messages name the step that behaved unexpectedly.

// ---------------------------------------------------------------------------
// The deploy pipeline
// ---------------------------------------------------------------------------

// deployStack is one stack group in the hand-written form (design §5.5's
// fan-out form collapsed into explicit steps, which is what §3.5 says the first
// delivery looks like without step-group templates).
type deployStack struct {
	// Name is the stack, and the suffix of its discover/plan/apply steps.
	Name string
	// Root is the stack directory relative to the staged source tree.
	Root string
	// ImportFrom names upstream APPLY steps whose outputs this stack's plan
	// consumes as TF_VAR_*. It also creates the DAG edge, so it is both the
	// data dependency and the ordering one.
	ImportFrom []string
	// Leaf selects the branch form: the plan step becomes `type: branch` and
	// names the apply step in APPLY_STEP, so an empty plan SKIPS the apply
	// rather than running a container that no-ops. Per the plan's branch-form
	// cascade, only a stack with no consumers may use it.
	Leaf bool
	// Env is extra step environment for this stack's plan/apply/drift steps.
	Env map[string]string
}

func (d deployStack) root() string {
	if d.Root != "" {
		return d.Root
	}
	return "stacks/" + d.Name
}

// infraDeployFixture is the hermetic fixture repo plus the three volumes the
// pipeline needs: the staged source tree, the Terraform state, and the provider
// mirror.
type infraDeployFixture struct {
	*infraFixture

	src, state, cache             string
	hostSrc, hostState, hostCache string

	// namedVolumes maps a logical volume name (src, tfstate, tfcache) to a
	// Docker/Podman named volume, replacing the bind source for that volume. It
	// is empty for every scenario but the fresh-volume one; see
	// newInfraFreshVolumeFixture.
	namedVolumes map[string]string
	// freshVolumes omits the `prepare` step on the first-run fresh-volume
	// scenario (both Docker/Podman named volumes and fresh Kubernetes RWX PVC
	// subPaths).
	freshVolumes bool
}

// reagentImageUID/GID are the unprivileged user every reagent role runs as
// (build/Dockerfile.reagents's runtime stage).
const (
	reagentImageUID = 10001
	reagentImageGID = 10001
)

// volumeSource renders one volume's `source:` body: the pre-provisioned RWX PVC
// on Kubernetes, a Docker/Podman named volume when the scenario asked for one,
// otherwise the host bind path.
func (f *infraDeployFixture) volumeSource(logical, hostPath string) string {
	if f.s.engineType == "kubernetes" {
		return fmt.Sprintf("pvc: %q", f.s.k8sInfraPVC())
	}
	if name, ok := f.namedVolumes[logical]; ok {
		return fmt.Sprintf("volume: %q", name)
	}
	return fmt.Sprintf("bind: %q", hostPath)
}

// newInfraDeployFixture materializes the fixture repo and lays out the volumes.
//
// The three directories are separate on purpose. `src` is wiped and re-cloned
// on every run (the materialize role requires a clean destination), so state
// cannot live in the stack directories the way the fixture's `backend "local"`
// block says it does — it is redirected to `state` with `-backend-config`
// instead. `cache` is the provider mirror, written by exactly one step.
func (s *IntegrationTestSuite) newInfraDeployFixture(name string) *infraDeployFixture {
	s.T().Helper()

	base := s.newInfraFixture(name)
	f := &infraDeployFixture{
		infraFixture: base,
		src:          filepath.Join(base.workspace, "src"),
		state:        filepath.Join(base.workspace, "state"),
		cache:        filepath.Join(base.workspace, "cache"),
		hostSrc:      filepath.Join(base.hostWorkspace, "src"),
		hostState:    filepath.Join(base.hostWorkspace, "state"),
		hostCache:    filepath.Join(base.hostWorkspace, "cache"),
	}
	for _, dir := range []string{f.src, f.state, f.cache} {
		s.prepareBindDirForReagent(dir)
	}
	return f
}

// prepareBindDirForReagent prepares one host directory for a bind-mounted
// reagent volume.
//
// On Docker (rootful daemon, no userns remap), a BIND mount takes the host
// directory's ownership as it finds it — the image's own /src, /cache and
// /state (and their 10001:10001 ownership) only reach a volume the engine
// populates from the image, i.e. a fresh named volume. For a bind mount or
// Kubernetes PVC subPath, the fixture directory supplies the ownership and
// permissions.
//
// On rootless Podman, container uid 10001 maps into the host user's subuid
// range (not host uid 10001), while this test runner container runs as host
// uid 0 outside Podman's user namespace. Chowning to host 10001:10001 with
// 0775 would leave both container uid 0 (`prepare`) and container uid 10001
// (the reagent roles) with only the read/execute `other` bits and fail every
// bind-backed scenario with EACCES. Opening the bind mount root to 0777 lets
// rootless Podman's mapped uids write into the fixture dirs while
// TestInfraFreshVolumesAreWritable still exercises
// fresh Podman named volumes with zero bind-mount chmodding.
func (s *IntegrationTestSuite) prepareBindDirForReagent(dir string) {
	s.T().Helper()
	s.Require().NoError(os.MkdirAll(dir, 0o755))
	if s.engineType == "podman" {
		s.Require().NoError(os.Chmod(dir, 0o777))
		return
	}
	s.Require().NoError(os.Chown(dir, reagentImageUID, reagentImageGID))
	s.Require().NoError(os.Chmod(dir, 0o775))
}

// newInfraFreshVolumeFixture gives the first pipeline run empty storage.
// Docker and Podman copy mount-point ownership from the first image to mount a
// named volume. Kubernetes gets fresh subPaths with the fixture's UID and GID.
func (s *IntegrationTestSuite) newInfraFreshVolumeFixture(name string) *infraDeployFixture {
	s.T().Helper()

	f := s.newInfraDeployFixture(name)
	f.freshVolumes = true
	if s.engineType == "kubernetes" {
		// On Kubernetes, image mount-point ownership does not populate a PVC
		// (docs/infrastructure-deployment.md): the cluster-side prerequisite is
		// pre-provisioned 10001:10001 ownership (or fsGroup). newInfraDeployFixture
		// already prepared fresh empty 10001:10001 subPaths under the RWX PVC.
		return f
	}
	stamp := time.Now().UnixNano()
	f.namedVolumes = map[string]string{}
	for _, logical := range []string{"src", "tfstate", "tfcache"} {
		volume := fmt.Sprintf("caesium-it-%s-%d-%s", name, stamp, logical)
		f.namedVolumes[logical] = volume
		s.T().Cleanup(func() { s.removeNamedVolume(volume) })
	}
	return f
}

// removeNamedVolume deletes one named volume through the active engine's API
// (Docker or Podman), so a lane that runs this scenario repeatedly does not
// accumulate them. Best effort: a volume that outlives the run is clutter,
// never a failed assertion.
func (s *IntegrationTestSuite) removeNamedVolume(name string) {
	s.T().Helper()

	// t.Context() is already cancelled by the time cleanups run.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if s.engineType == "podman" {
		uri := strings.TrimSpace(os.Getenv("CAESIUM_PODMAN_URI"))
		if uri == "" {
			s.T().Logf("CAESIUM_PODMAN_URI unset; skipping cleanup of podman volume %s", name)
			return
		}
		conn, err := bindings.NewConnection(ctx, uri)
		if err != nil {
			s.T().Logf("could not connect to podman to remove volume %s: %v", name, err)
			return
		}
		if err := podmanvolumes.Remove(conn, name, &podmanvolumes.RemoveOptions{Force: new(true)}); err != nil {
			s.T().Logf("could not remove podman volume %s: %v", name, err)
		}
		return
	}

	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", dockerSocket())
		},
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		"http://docker/volumes/"+url.PathEscape(name)+"?force=true", nil)
	if err != nil {
		s.T().Logf("could not build the request to remove volume %s: %v", name, err)
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		s.T().Logf("could not remove volume %s: %v", name, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
}

// writePipelinePreamble emits the header, the volumes, and the three steps
// every pipeline over this fixture shares: clear the workspace, materialize the
// source, warm the provider mirror.
func (s *IntegrationTestSuite) writePipelinePreamble(b *strings.Builder, f *infraDeployFixture, alias, sparse string) {
	s.T().Helper()

	fmt.Fprintf(b, `
apiVersion: v1
kind: Job
metadata:
  alias: %s%s
trigger:
  type: cron
  configuration:
    expression: "0 0 31 2 *"
volumes:
  - name: fixture
    source:
      %s
  - name: src
    source:
      %s
  - name: tfstate
    source:
      %s
  - name: tfcache
    source:
      %s
steps:
`, alias, s.infraCacheMetadata(),
		s.infraVolumeSource(f.hostRepo),
		f.volumeSource("src", f.hostSrc),
		f.volumeSource("tfstate", f.hostState),
		f.volumeSource("tfcache", f.hostCache))

	// The materialize role refuses a non-empty destination, so the previous
	// run's tree is cleared first. Both steps are cache: false — they must run
	// on EVERY run, because a cached checkout would pin the pipeline to
	// whatever tree the first run happened to stage and no edit would ever be
	// seen again.
	//
	// The clearing step is omitted on fresh named volumes, and not merely
	// because there is nothing to clear: Docker populates a fresh named volume
	// from the image of the container that mounts it FIRST, so putting the
	// alpine:3.23 step in front of the checkout would create /src root-owned
	// (that image has no /src) and the reagent role behind it could not write to
	// it. Letting a reagent image touch the volume first is what makes the image's
	// own ownership apply.
	checkoutDeps := ""
	if !f.freshVolumes {
		fmt.Fprintf(b, `  - name: prepare
    image: alpine:3.23
    cache: false
    command: ["sh", "-c", "find /src -mindepth 1 -delete && echo cleared"]
    volumeMounts:
      - %s
    next: [checkout]

`, s.infraVolumeMount("src", "/src", f.subPath("workspace", "src"), false))
		checkoutDeps = "    dependsOn: [prepare]\n"
	}
	fmt.Fprintf(b, `  - name: checkout
    image: %s
    cache: false
%s    env:
      GIT_URL: "file:///fixture"
      GIT_REF: "main"
      GIT_SPARSE: %q
      DEST: "/src"
    volumeMounts:
      - %s
      - %s

  - name: warm-cache
    image: %s
    cache: false
    dependsOn: [checkout]
    env:
      SRC: "/src"
      CACHE_DIR: "/cache"
    volumeMounts:
      - %s
      - %s
`, s.reagentImage("git-source"), checkoutDeps, sparse,
		s.infraVolumeMount("fixture", "/fixture", f.subPath("repo"), true),
		s.infraVolumeMount("src", "/src", f.subPath("workspace", "src"), false),
		s.reagentImage("tf-warm"),
		s.infraVolumeMount("src", "/src", f.subPath("workspace", "src"), true),
		s.infraVolumeMount("tfcache", "/cache", f.subPath("workspace", "cache"), false))
}

// deployManifest renders the hand-written three-step-per-stack pipeline.
func (s *IntegrationTestSuite) deployManifest(f *infraDeployFixture, alias, sparse string, stacks []deployStack) string {
	s.T().Helper()

	var b strings.Builder
	s.writePipelinePreamble(&b, f, alias, sparse)

	for _, stack := range stacks {
		planDeps := append([]string{"discover-" + stack.Name, "warm-cache"}, stack.ImportFrom...)

		fmt.Fprintf(&b, `
  - name: discover-%[1]s
    image: %[2]s
    dependsOn: [checkout]
    env:
      SCAN_ROOT: "/src/%[3]s"
      TF_WORKSPACE: "default"
    volumeMounts:
      - %[6]s

  - name: plan-%[1]s
    image: %[4]s
    command: %[7]s
    cache:
      version: 1
      chain: values
    dependsOn: [%[5]s]
`, stack.Name, s.reagentImage("tf-discover"), stack.root(), s.reagentImage("tf-runner"), strings.Join(planDeps, ", "),
			s.infraVolumeMount("src", "/src", f.subPath("workspace", "src"), true),
			s.infraRunnerCommand("tf-plan"))

		if stack.Leaf {
			fmt.Fprintf(&b, "    type: branch\n    next: [apply-%s]\n", stack.Name)
		}
		b.WriteString("    env:\n")
		s.writeRunnerEnv(&b, f, stack)
		if len(stack.ImportFrom) > 0 {
			fmt.Fprintf(&b, "      IMPORT_OUTPUTS_FROM: %q\n", strings.Join(stack.ImportFrom, ","))
		}
		if stack.Leaf {
			fmt.Fprintf(&b, "      APPLY_STEP: %q\n", "apply-"+stack.Name)
		}
		s.writeRunnerMounts(&b, f)

		// The dataset name carries the job alias as its environment segment.
		// A dataset is global — Caesium rejects two jobs producing the same
		// name outright — and each scenario here applies its own job over its
		// own fixture, so a fixed "test" segment would make the second scenario
		// to run fail at apply time. The spec's own form is
		// `stack:prod/${CAESIUM_PARTITION}`, i.e. environment then stack, so
		// this is that shape with the scenario standing in for the environment.
		fmt.Fprintf(&b, `
  - name: apply-%[1]s
    image: %[2]s
    command: %[4]s
    cache:
      version: 1
      chain: values
      ttl: never
    dependsOn: [plan-%[1]s]
    datasets:
      produces:
        - name: "stack:%[3]s/%[1]s"
    env:
      PLAN_STEP: "plan-%[1]s"
`, stack.Name, s.reagentImage("tf-runner"), alias, s.infraRunnerCommand("tf-apply"))
		s.writeRunnerEnv(&b, f, stack)
		s.writeRunnerMounts(&b, f)
	}

	return b.String()
}

// writeRunnerEnv emits the environment every tf-runner phase of one stack
// shares.
//
// ARTIFACT_DIR is stack-scoped (`/state/<stack>-artifacts`), not the shipped
// manifests' fixed `/state/artifacts`. The two shipped examples give every
// stack its own physical `tfstate-<stack>` volume mounted at `/state`, so a
// fixed subpath never collides; this lane's fixture mounts ONE shared
// `tfstate` volume at `/state` for every stack (see newInfraDeployFixture),
// differentiated only by BACKEND_CONFIG's filename. Reusing the shipped
// fixed subpath here would point every stack's `tf-runner` at the same
// TF_DATA_DIR (`<ARTIFACT_DIR>/tfdata`) and let concurrent stacks' `terraform
// init -reconfigure` corrupt one another's `.terraform/` — see the
// cross-job-sharing note in docs/examples/infra-drift.job.yaml point 2.
func (s *IntegrationTestSuite) writeRunnerEnv(b *strings.Builder, _ *infraDeployFixture, stack deployStack) {
	fmt.Fprintf(b, `      STACK_ROOT: "/src/%s"
      TF_WORKSPACE: "default"
      TF_CLI_CONFIG_FILE: "/cache/terraformrc"
      ARTIFACT_DIR: "/state/%s-artifacts"
      BACKEND_CONFIG: "path=/state/%s.tfstate"
`, stack.root(), stack.Name, stack.Name)
	for _, key := range sortedKeys(stack.Env) {
		fmt.Fprintf(b, "      %s: %q\n", key, stack.Env[key])
	}
}

// writeRunnerMounts emits the volume mounts every tf-runner phase shares.
//
// `src` is readOnly here, mirroring both shipped manifests
// (docs/examples/infra-deploy.job.yaml, docs/examples/infra-drift.job.yaml):
// discover, plan, apply, and drift all read the checked-out tree but never
// write to it, and ARTIFACT_DIR above relocates Terraform's data directory
// and plan artifact onto the state volume so nothing needs to write under
// `/src`. Without this the lane exercised a mount shape (read-write `src`,
// default in-tree ARTIFACT_DIR) that neither shipped example uses.
//
// The cache volume is readOnly on every step but warm-cache. That is the
// single-writer invariant of design §3.4: a filesystem mirror is safe under
// parallel `init` only because nothing else writes to it, and `readOnly: true`
// is the shipped primitive that enforces it (§5.7).
func (s *IntegrationTestSuite) writeRunnerMounts(b *strings.Builder, f *infraDeployFixture) {
	fmt.Fprintf(b, `    volumeMounts:
      - %s
      - %s
      - %s
`,
		s.infraVolumeMount("src", "/src", f.subPath("workspace", "src"), true),
		s.infraVolumeMount("tfstate", "/state", f.subPath("workspace", "state"), false),
		s.infraVolumeMount("tfcache", "/cache", f.subPath("workspace", "cache"), true),
	)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	return append(keys, slices.Sorted(maps.Keys(m))...)
}

// threeStackDeploy is the §5.5 shape: network exports a vpc_id that app-web
// consumes, account is ordered alongside but consumes nothing, and app-web is
// the only leaf and therefore the only stack allowed the branch form.
func threeStackDeploy() []deployStack {
	return []deployStack{
		{Name: "network"},
		{Name: "account"},
		// app-web imports from BOTH upstream applies — the diamond form the
		// contract allows (`IMPORT_OUTPUTS_FROM=<step>[,<step>]`). A
		// single-element import would leave the whole multi-import path
		// unexercised by the lane, and that path is where a shared protocol key
		// published by every apply collides with itself: two upstream applies
		// each carrying `caesium_outputs_published` used to fail this plan step
		// outright, naming a variable no operator ever wrote. app-web declares
		// no `account_id` variable, which is the normal case and the reason
		// TF_VAR_ rather than -var is the transport: an upstream stack's outputs
		// serve every consumer, not just this one.
		{Name: "app-web", ImportFrom: []string{"apply-network", "apply-account"}, Leaf: true},
	}
}

// deployRun is one run of the pipeline plus the views the assertions need.
type deployRun struct {
	job      *jobSummary
	run      *runResponse
	statuses map[string]string
	outputs  map[string]map[string]string
}

// applyDeployJob applies the manifest once. Later runs re-use the same job so
// the cache keys line up run over run.
func (s *IntegrationTestSuite) applyDeployJob(f *infraDeployFixture, alias, sparse string, stacks []deployStack) *jobSummary {
	s.T().Helper()

	dir := s.writeJobManifest(s.deployManifest(f, alias, sparse, stacks))
	defer func() { _ = os.RemoveAll(dir) }()

	s.runCLI("job", "apply", "--path", dir, "--server", s.caesiumURL)
	return s.requireJobByAlias(alias)
}

// runDeploy triggers one run and waits for it.
func (s *IntegrationTestSuite) runDeploy(job *jobSummary, label string) deployRun {
	s.T().Helper()

	runID := s.triggerRun(job.ID)
	run := s.awaitRun(job.ID, runID, 10*time.Minute)
	result := deployRun{
		job:      job,
		run:      run,
		statuses: s.taskStatusesByName(job.ID, run),
		outputs:  s.taskOutputsByName(job.ID, run),
	}
	s.T().Logf("%s: run %s -> %s, statuses %v", label, runID, run.Status, result.statuses)
	return result
}

// requireGreen fails with the whole status map, which is the only useful thing
// to look at when a twelve-step pipeline goes red.
func (s *IntegrationTestSuite) requireGreen(r deployRun, label string) {
	s.T().Helper()
	if r.run.Status == "succeeded" {
		return
	}
	for _, task := range r.run.Tasks {
		if task.Error != "" {
			s.T().Logf("%s: task %s failed: %s", label, task.ID, task.Error)
		}
	}
	s.Require().Equal("succeeded", r.run.Status, "%s failed; statuses: %v", label, r.statuses)
}

// requireStackStatuses asserts the exact {re-ran, cached, skipped} partition
// across every stack's plan and apply, naming the offender.
//
// This is the load-bearing assertion of the whole plan (design §9 #2). A
// deploy system that re-applies everything is green; so is one that applies
// nothing. Only the partition distinguishes a working change gate from a broken
// one, so the failure message says which step behaved unexpectedly rather than
// dumping a map and leaving the reader to diff it.
func (s *IntegrationTestSuite) requireStackStatuses(r deployRun, label string, want map[string]string) {
	s.T().Helper()

	var wrong []string
	for step, expected := range want {
		if got := r.statuses[step]; got != expected {
			wrong = append(wrong, fmt.Sprintf("%s was %q, expected %q", step, got, expected))
		}
	}
	sort.Strings(wrong)
	s.Require().Emptyf(wrong, "%s: %s\nfull statuses: %v", label, strings.Join(wrong, "; "), r.statuses)
}

// ---------------------------------------------------------------------------
// §9 #1–#5, #9: the change gate
// ---------------------------------------------------------------------------

// TestInfraDeployReAppliesOnlyWhatChanged is design §9 scenarios 1–5 and 9,
// driven as one sequence over a single fixture because each assertion is about
// the DIFFERENCE between consecutive runs.
func (s *IntegrationTestSuite) TestInfraDeployReAppliesOnlyWhatChanged() {
	s.requireInfraLane()

	f := s.newInfraDeployFixture("deploy")
	alias := fmt.Sprintf("infra-deploy-%d", time.Now().UnixNano())
	job := s.applyDeployJob(f, alias, "stacks/** modules/**", threeStackDeploy())

	// ---- Run 1: the baseline deploy -------------------------------------
	first := s.runDeploy(job, "run 1 (baseline)")
	s.requireGreen(first, "run 1")
	s.requireStackStatuses(first, "run 1", map[string]string{
		"plan-network": "succeeded", "apply-network": "succeeded",
		"plan-account": "succeeded", "apply-account": "succeeded",
		"plan-app-web": "succeeded", "apply-app-web": "succeeded",
	})

	// The propose contract the Console renders (§5.6, and the E1 renderer's
	// exact expectations): a kind, a summary that is a JSON-encoded STRING, and
	// an artifact key naming a sibling reference.
	planOut := first.outputs["plan-network"]
	s.Require().NotNil(planOut, "plan-network emitted no output row")
	s.Equal("terraform.plan.v1", planOut["proposal_kind"])
	s.Equal("plan", planOut["proposal_artifact"])
	var summary struct {
		Add       int `json:"add"`
		Resources []struct {
			Address string `json:"address"`
			Action  string `json:"action"`
		} `json:"resources"`
	}
	s.Require().NoError(json.Unmarshal([]byte(planOut["proposal_summary"]), &summary),
		"proposal_summary must be a JSON-encoded string, got %q", planOut["proposal_summary"])
	s.Positive(summary.Add, "the first plan should create resources")
	s.NotEmpty(summary.Resources, "the summary should list the resources it counted")
	// The artifact rides as an encoded output reference: path plus digest plus
	// size, with the digest folded into the consuming step's identity hash.
	// The Console decodes exactly this shape.
	var artifact struct {
		Ref    int    `json:"caesiumOutputRef"`
		Path   string `json:"path"`
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	}
	s.Require().NoErrorf(json.Unmarshal([]byte(planOut[planOut["proposal_artifact"]]), &artifact),
		"proposal_artifact names key %q, whose stored value is not an output reference: %q",
		planOut["proposal_artifact"], planOut[planOut["proposal_artifact"]])
	s.Equal(1, artifact.Ref, "the reference should carry its encoding version")
	// The artifact lives under ARTIFACT_DIR (writeRunnerEnv), not under `/src`:
	// `src` is mounted readOnly for plan/apply (writeRunnerMounts), mirroring
	// both shipped manifests, so `tf-runner` cannot place it there.
	s.True(strings.HasPrefix(artifact.Path, "/state/network-artifacts/"), "artifact path = %q", artifact.Path)
	s.True(strings.HasPrefix(artifact.Digest, "sha256:"), "artifact digest = %q", artifact.Digest)
	s.Positive(artifact.Size, "the artifact reference reported no size")

	// The cross-stack wiring: app-web's endpoint embeds all three spellings the
	// network exported. vpcId and db-url cannot be recovered by lowercasing the
	// folded env suffix; only the real server-generated name index can put them
	// under the Terraform variables this required-variable stack declares.
	vpcID := first.outputs["apply-network"]["vpc_id"]
	vpcCamel := first.outputs["apply-network"]["vpcId"]
	dbURL := first.outputs["apply-network"]["db-url"]
	s.Require().NotEmpty(vpcID, "apply-network published no vpc_id")
	s.Require().NotEmpty(vpcCamel, "apply-network published no vpcId")
	s.Require().NotEmpty(dbURL, "apply-network published no db-url")
	s.Contains(first.outputs["apply-app-web"]["endpoint"], vpcID,
		"app-web did not receive network's vpc_id as TF_VAR_vpc_id")
	s.Contains(first.outputs["apply-app-web"]["endpoint"], vpcCamel,
		"app-web did not receive network's vpcId as TF_VAR_vpcId")
	s.Contains(first.outputs["apply-app-web"]["endpoint"], dbURL,
		"app-web did not receive network's db-url as TF_VAR_db-url")
	s.Equal("1", first.outputs["apply-network"]["caesium_output_name_index_required"],
		"tf-apply did not persist the old-server compatibility sentinel")

	// The diamond import, end to end: both upstream applies' outputs arrive as
	// TF_VAR_*, and the protocol sentinel every apply publishes does NOT — it
	// would otherwise collide with itself across the two steps and fail this
	// plan.
	planLog := s.taskLog(job.ID, first.run.ID, s.jobTaskIDByName(job.ID, "plan-app-web"))
	s.Contains(planLog, "TF_VAR_vpc_id <- CAESIUM_OUTPUT_APPLY_NETWORK_VPC_ID",
		"plan-app-web did not import network's output")
	s.Contains(planLog, "TF_VAR_vpcId <- CAESIUM_OUTPUT_APPLY_NETWORK_VPCID",
		"plan-app-web lowercased network's mixed-case output")
	s.Contains(planLog, "TF_VAR_db-url <- CAESIUM_OUTPUT_APPLY_NETWORK_DB_URL",
		"plan-app-web replaced network's dashed output with an underscore")
	s.Contains(planLog, "TF_VAR_account_id <- CAESIUM_OUTPUT_APPLY_ACCOUNT_ACCOUNT_ID",
		"plan-app-web did not import account's output; the multi-step import is unexercised")
	s.NotContains(planLog, "TF_VAR_caesium_outputs_published",
		"the protocol sentinel was exported as a Terraform variable")
	s.NotContains(planLog, "TF_VAR_caesium_output_name_index_required",
		"the index-required sentinel was exported as a Terraform variable")

	// §9 #9: the sensitive output must not have escaped anywhere.
	s.assertSensitiveOutputNeverEscaped(f, job, first)

	// ---- Run 2: nothing changed (§9 #1, #5) -----------------------------
	second := s.runDeploy(job, "run 2 (unchanged)")
	s.requireGreen(second, "run 2")
	s.requireStackStatuses(second, "run 2 (unchanged repo)", map[string]string{
		"plan-network": "cached", "apply-network": "cached",
		"plan-account": "cached", "apply-account": "cached",
		"plan-app-web": "cached", "apply-app-web": "cached",
	})
	// The warm step is never Caesium-cached — it always starts a container and
	// self-checks the marker INSIDE the volume, which is what makes a recreated
	// volume self-healing (§6.3).
	s.Equal("succeeded", second.statuses["warm-cache"],
		"the warm step must always run; a cache hit would mean no container looked inside the volume")
	warmLog := s.taskLog(job.ID, second.run.ID, s.jobTaskIDByName(job.ID, "warm-cache"))
	s.Contains(warmLog, "already warm",
		"the second run's warm step should have exited on its marker, not re-mirrored")

	// ---- Run 3: edit one stack (§9 #2 — LOAD-BEARING) -------------------
	//
	// The edit has to change what Terraform would DO, not merely what discover
	// digests: an edit that produces an empty plan would leave app-web's apply
	// skipped by the branch marker, and the scenario would be asserting the
	// wrong thing. app-web's replica_count is pinned by extra.auto.tfvars.json,
	// which overrides the variable's default, so that file is the one to move.
	f.EditFile("stacks/app-web/extra.auto.tfvars.json", "{\n  \"replica_count\": 7\n}\n")
	third := s.runDeploy(job, "run 3 (app-web edited)")
	s.requireGreen(third, "run 3")
	s.requireStackStatuses(third, "run 3: editing stacks/app-web must re-run app-web AND NOTHING ELSE", map[string]string{
		"plan-network": "cached", "apply-network": "cached",
		"plan-account": "cached", "apply-account": "cached",
		"plan-app-web": "succeeded", "apply-app-web": "succeeded",
	})

	// ---- Run 4: edit a shared module (§9 #3) ----------------------------
	f.EditFile("modules/vpc/main.tf", s.editedVPCModule(f))
	fourth := s.runDeploy(job, "run 4 (modules/vpc edited)")
	s.requireGreen(fourth, "run 4")
	s.requireStackStatuses(fourth, "run 4: editing modules/vpc must re-run exactly its users (network, app-web)", map[string]string{
		"plan-network": "succeeded", "apply-network": "succeeded",
		"plan-account": "cached", "apply-account": "cached",
		"plan-app-web": "succeeded", "apply-app-web": "succeeded",
	})

	// ---- Run 5: change network's exported value (§9 #4) -----------------
	// app-web's own code and fingerprint are untouched here; only the VALUE
	// network exports moves. Under `chain: values` that still has to bust
	// app-web's plan, or a stack would keep deploying against a stale upstream.
	f.EditFile("stacks/network/main.tf",
		strings.Replace(f.ReadFile("stacks/network/main.tf"), `name       = "network"`, `name       = "network-renamed"`, 1))
	beforeVPC := fourth.outputs["apply-network"]["vpc_id"]
	fifth := s.runDeploy(job, "run 5 (network's vpc_id changed)")
	s.requireGreen(fifth, "run 5")
	s.requireStackStatuses(fifth, "run 5: a changed upstream OUTPUT must re-plan app-web though its code is untouched", map[string]string{
		"plan-network": "succeeded", "apply-network": "succeeded",
		"plan-account": "cached", "apply-account": "cached",
		"plan-app-web": "succeeded", "apply-app-web": "succeeded",
	})
	s.NotEqual(beforeVPC, fifth.outputs["apply-network"]["vpc_id"],
		"the edit was supposed to move network's vpc_id; without that this scenario proves nothing")
	s.Contains(fifth.outputs["apply-app-web"]["endpoint"], fifth.outputs["apply-network"]["vpc_id"],
		"app-web re-planned but against the old vpc_id")

	// discover is not cache-gated by its own fingerprint — it is the thing that
	// PRODUCES the fingerprint — so it re-runs whenever the checkout moved, and
	// that is exactly why plan needs `chain: values`: under the default
	// transitive chain, discover-account re-running would bust plan-account.
	s.Equal("succeeded", fifth.statuses["discover-account"],
		"discover-account should have re-run (the tree moved), which is what makes plan-account staying cached meaningful")

	// ---- Run 6: edit an ASSET, not configuration ------------------------
	//
	// app-web renders stacks/app-web/templates/userdata.tftpl through
	// templatefile(), so this edit changes what Terraform deploys while every
	// *.tf file in the tree stays byte-identical. A fingerprint built from the
	// configuration globs alone reported app-web unchanged, and under
	// `chain: values` plan and apply both cache-hit — a green run that deployed
	// none of the edit. Only a live run proves this: the cache decision belongs
	// to the scheduler, not to the role binary a unit test can call.
	f.EditFile("stacks/app-web/templates/userdata.tftpl",
		"#!/bin/sh\necho \"app-web bootstrap for ${vpc_id}\"\necho \"asset edit\"\n")
	sixth := s.runDeploy(job, "run 6 (app-web asset edited)")
	s.requireGreen(sixth, "run 6")
	s.requireStackStatuses(sixth, "run 6: editing an asset templatefile() reads must re-run app-web AND NOTHING ELSE", map[string]string{
		"plan-network": "cached", "apply-network": "cached",
		"plan-account": "cached", "apply-account": "cached",
		"plan-app-web": "succeeded", "apply-app-web": "succeeded",
	})
}

// editedVPCModule changes the shared module in a way Terraform will act on.
//
// A cosmetic edit would move the fingerprint but produce an empty plan, and the
// leaf stack's apply would then be skipped rather than re-run — which would
// make this scenario assert something other than what it claims to.
func (s *IntegrationTestSuite) editedVPCModule(f *infraDeployFixture) string {
	s.T().Helper()
	original := f.ReadFile("modules/vpc/main.tf")
	edited := strings.Replace(original, "byte_length = 4", "byte_length = 6", 1)
	s.Require().NotEqual(original, edited, "modules/vpc no longer contains the line this edit targets")
	return edited
}

// assertSensitiveOutputNeverEscaped is design §9 scenario 9.
//
// The value is read out of Terraform's own state file, so the assertion is
// against the REAL secret rather than a pattern: if the value ever changes
// shape, the test still checks the right string. Three surfaces are covered
// because a step output reaches all three by three different code paths — the
// stored output row, the run API's serialization of it, and `caesium why`'s
// provenance rendering.
func (s *IntegrationTestSuite) assertSensitiveOutputNeverEscaped(f *infraDeployFixture, job *jobSummary, r deployRun) {
	s.T().Helper()

	secret := s.sensitiveStateValue(f, "network", "admin_token")
	s.Require().NotEmpty(secret, "the fixture's sensitive output was not found in state; this assertion would be vacuous")
	s.Require().GreaterOrEqual(len(secret), 16, "the canary is too short to be a meaningful needle")

	// 1. The task output row.
	applyOut := r.outputs["apply-network"]
	s.Require().NotNil(applyOut, "apply-network emitted no output row")
	s.NotContains(applyOut, "admin_token", "the sensitive output was published as a step output")
	for key, value := range applyOut {
		s.NotContainsf(value, secret, "the sensitive value leaked through output key %q", key)
	}
	// The non-sensitive outputs are still there — otherwise this would pass by
	// publishing nothing at all.
	s.NotEmpty(applyOut["vpc_id"], "apply-network published no non-sensitive outputs either")

	// 2. The run API response, serialized end to end.
	body := s.rawGET(fmt.Sprintf("/v1/jobs/%s/runs/%s", job.ID, r.run.ID))
	s.NotContains(body, secret, "the sensitive value reached the run API response")

	// 3. The persisted task log. This is the surface a real leak actually
	//    reached: terraform-exec tees a JSON command's raw response into the
	//    handle's stdout writer, so `show -json` and `terraform output -json` —
	//    which prints sensitive values IN FULL — landed there before that was
	//    fixed. The log is persisted and served by
	//    GET /v1/jobs/:id/runs/:run_id/logs, so it is API-reachable, and unit
	//    tests over the offline fixture would not notice a regression against
	//    the real image and the real server.
	for _, step := range []string{"plan-network", "apply-network"} {
		taskLog := s.taskLog(job.ID, r.run.ID, s.jobTaskIDByName(job.ID, step))
		s.Require().NotEmpty(taskLog, "%s produced no log; this assertion would be vacuous", step)
		s.NotContainsf(taskLog, secret, "the sensitive value reached %s's persisted task log", step)
	}

	// 4. caesium why --json, captured on stdout only.
	out, err := s.runCLIStdout("why", r.run.ID, "--job-id", job.ID, "--task", "apply-network",
		"--json", "--server", s.caesiumURL)
	s.Require().NoError(err, "caesium why failed")
	s.Require().NotEmpty(strings.TrimSpace(out), "caesium why --json wrote nothing to stdout")
	var explanation map[string]any
	s.Require().NoError(json.Unmarshal([]byte(out), &explanation), "caesium why --json is not parseable: %s", out)
	s.NotContains(out, secret, "the sensitive value reached caesium why --json")
}

// sensitiveStateValue reads one root-module output straight out of the stack's
// Terraform state file on the shared volume.
func (s *IntegrationTestSuite) sensitiveStateValue(f *infraDeployFixture, stack, output string) string {
	s.T().Helper()

	data, err := os.ReadFile(filepath.Join(f.state, stack+".tfstate"))
	s.Require().NoError(err, "reading %s state", stack)

	var state struct {
		Outputs map[string]struct {
			Value     any  `json:"value"`
			Sensitive bool `json:"sensitive"`
		} `json:"outputs"`
	}
	s.Require().NoError(json.Unmarshal(data, &state))
	meta, ok := state.Outputs[output]
	s.Require().Truef(ok, "state for %s has no output %q (outputs: %v)", stack, output, state.Outputs)
	s.Require().Truef(meta.Sensitive, "output %q is not marked sensitive in state; the fixture changed", output)
	value, ok := meta.Value.(string)
	s.Require().Truef(ok, "output %q is not a string", output)
	return value
}

// rawGET returns an API response body verbatim, so an assertion can scan the
// whole serialized payload rather than only the fields a typed struct happens
// to model.
func (s *IntegrationTestSuite) rawGET(path string) string {
	s.T().Helper()

	resp, err := s.doJSONRequest(http.MethodGet, s.caesiumURL+path, nil)
	s.Require().NoError(err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	s.Require().NoError(err)
	s.Require().Equal(http.StatusOK, resp.StatusCode, "GET %s: %s", path, body)
	return string(body)
}

// ---------------------------------------------------------------------------
// The drift job (design §3.2, §6.6)
// ---------------------------------------------------------------------------

// driftManifest renders the drift job: the same materialize and warm steps, one
// `tf-drift` step per stack, and nothing else.
//
// Every drift step carries `cache: false`, not merely "no cache block".
//
// The design says drift steps carry no cache block, which is correct when the
// server's cache default is off — but this lane runs with
// CAESIUM_CACHE_ENABLED=true, and an omitted block then means "cacheable". The
// drift step's cache key is its spec plus its predecessors' outputs, and NONE
// of those move when a resource is deleted out of band: the repo is identical,
// so the second run would be a cache hit replaying drift=false and the drift
// job would report clean forever. Caching the thing whose entire purpose is to
// detect out-of-band change defeats it, so the manifest says so explicitly
// rather than depending on a server default.
func (s *IntegrationTestSuite) driftManifest(f *infraDeployFixture, alias, sparse string, stacks []deployStack) string {
	s.T().Helper()

	var b strings.Builder
	s.writePipelinePreamble(&b, f, alias, sparse)

	previous := "warm-cache"
	for _, stack := range stacks {
		fmt.Fprintf(&b, `
  - name: drift-%[1]s
    image: %[2]s
    command: %[4]s
    cache: false
    dependsOn: [%[3]s]
    env:
`, stack.Name, s.reagentImage("tf-runner"), previous, s.infraRunnerCommand("tf-drift"))
		s.writeRunnerEnv(&b, f, stack)
		s.writeRunnerMounts(&b, f)
		// Serialized rather than parallel so a failing stack cannot race a
		// healthy one into being skipped, which would make the "the other
		// stacks still report clean" half of the assertion flaky.
		previous = "drift-" + stack.Name
	}
	return b.String()
}

// driftDeployStacks is what the drift scenario deploys first: network, the
// canary whose provider read consults the real world, and app-web — which
// declares a required variable with no default and consumes it from network.
func driftDeployStacks(canaryPath string) []deployStack {
	return []deployStack{
		{Name: "network"},
		{
			Name: "canary",
			Root: "drift/canary",
			Env:  map[string]string{"TF_VAR_canary_path": canaryPath},
		},
		{Name: "app-web", ImportFrom: []string{"apply-network"}, Leaf: true},
	}
}

// driftJobStacks is the drift job's unit set over the same stacks.
//
// app-web is the reason this is a separate list. A drift job contains NO apply
// steps (design §6.6: checkout + warm + one tf-drift per stack), so
// IMPORT_OUTPUTS_FROM has nothing to import from — and app-web declares
// `variable "vpc_id"` with no default on purpose, so `plan -refresh-only
// -input=false` over it fails outright with "No value for required variable".
// A drift job must therefore PIN its cross-stack variables in its own step env,
// which is what TF_VAR_vpc_id does here. Without app-web the drift job would
// ship covering only the stacks that happen to have no cross-stack inputs, and
// an operator would meet the gap as a red drift run.
func driftJobStacks(canaryPath, vpcID, vpcCamel, dbURL string) []deployStack {
	return []deployStack{
		{Name: "network"},
		{Name: "app-web", Env: map[string]string{
			"TF_VAR_vpc_id": vpcID,
			"TF_VAR_vpcId":  vpcCamel,
			"TF_VAR_db-url": dbURL,
		}},
		{
			Name: "canary",
			Root: "drift/canary",
			Env:  map[string]string{"TF_VAR_canary_path": canaryPath},
		},
	}
}

// TestInfraDriftJobGoesRedOnAnOutOfBandChange is design §9's drift scenario and
// the reason §3.2 calls the drift job mandatory rather than optional.
//
// The fingerprint gate answers "did my code change?" and is blind to drift by
// construction. This job is the only thing that closes that hole, so it has to
// be proven to (a) stay green and quiet when nothing has moved, (b) go RED —
// not green-with-a-warning — when something has, and (c) never be served from
// cache.
func (s *IntegrationTestSuite) TestInfraDriftJobGoesRedOnAnOutOfBandChange() {
	s.requireInfraLane()

	f := s.newInfraDeployFixture("drift")
	canaryFile := filepath.Join(f.state, "canary.txt")

	// Deploy first: a drift job over a stack that was never applied has nothing
	// to refresh, and "clean" would be indistinguishable from "empty".
	deployAlias := fmt.Sprintf("infra-drift-deploy-%d", time.Now().UnixNano())
	deployJob := s.applyDeployJob(f, deployAlias, "stacks/** modules/** drift/**", driftDeployStacks("/state/canary.txt"))
	deployed := s.runDeploy(deployJob, "deploy")
	s.requireGreen(deployed, "deploy")
	s.Require().FileExists(canaryFile, "the deploy did not create the resource the drift job watches")

	// The drift job pins app-web's cross-stack variable itself, because it has
	// no apply step to import it from.
	vpcID := deployed.outputs["apply-network"]["vpc_id"]
	vpcCamel := deployed.outputs["apply-network"]["vpcId"]
	dbURL := deployed.outputs["apply-network"]["db-url"]
	s.Require().NotEmpty(vpcID, "apply-network published no vpc_id to pin")
	s.Require().NotEmpty(vpcCamel, "apply-network published no vpcId to pin")
	s.Require().NotEmpty(dbURL, "apply-network published no db-url to pin")
	stacks := driftJobStacks("/state/canary.txt", vpcID, vpcCamel, dbURL)

	driftAlias := fmt.Sprintf("infra-drift-%d", time.Now().UnixNano())
	dir := s.writeJobManifest(s.driftManifest(f, driftAlias, "stacks/** modules/** drift/**", stacks))
	defer func() { _ = os.RemoveAll(dir) }()
	s.runCLI("job", "apply", "--path", dir, "--server", s.caesiumURL)
	driftJob := s.requireJobByAlias(driftAlias)

	// ---- Clean state: green, drift=false --------------------------------
	clean := s.runDeploy(driftJob, "drift run 1 (clean)")
	s.requireGreen(clean, "drift run 1: a clean stack must not raise an incident")
	for _, stack := range []string{"network", "canary", "app-web"} {
		step := "drift-" + stack
		s.Equal("succeeded", clean.statuses[step], "%s should have run and passed", step)
		s.Equal("false", clean.outputs[step]["drift"], "%s reported drift on a clean stack", step)
		s.NotContains(clean.outputs[step], "drift_summary", "%s reported a summary with no drift", step)
		// A refresh-only plan is not something anyone applies, so offering it as
		// a reviewable artifact would invite exactly that.
		s.NotContains(clean.outputs[step], "proposal_artifact", "%s emitted an artifact", step)
	}

	// ---- Out-of-band change: red, drift=true ----------------------------
	s.Require().NoError(os.Remove(canaryFile), "removing the managed file out of band")

	drifted := s.runDeploy(driftJob, "drift run 2 (out-of-band deletion)")
	s.Require().Equal("failed", drifted.run.Status,
		"drift must make the run RED so the shipped notification, callback and remediation paths fire; statuses: %v",
		drifted.statuses)
	s.Equal("failed", drifted.statuses["drift-canary"], "the drifted stack's step must fail")

	canary := drifted.outputs["drift-canary"]
	s.Require().NotNil(canary, "the drift step failed without emitting its output; the operator gets a red run and no diagnosis")
	s.Equal("true", canary["drift"])
	s.Require().NotEmpty(canary["drift_summary"], "drift was reported with no summary")
	var summary struct {
		Destroy int `json:"destroy"`
		Outputs int `json:"outputs"`
	}
	s.Require().NoError(json.Unmarshal([]byte(canary["drift_summary"]), &summary),
		"drift_summary must be a JSON-encoded string, got %q", canary["drift_summary"])
	s.Positive(summary.Destroy+summary.Outputs,
		"drift was reported with an all-zero summary, which reads as a false alarm: %s", canary["drift_summary"])

	// The healthy stack is still reported healthy, and — the point of `cache:
	// false` — it RAN rather than replaying the previous run's answer. A cached
	// drift step would report clean forever.
	for _, stack := range []string{"network", "app-web"} {
		step := "drift-" + stack
		s.Equal("succeeded", drifted.statuses[step], "the healthy stack %q should still pass", stack)
		s.NotEqual("cached", drifted.statuses[step],
			"a cached drift step defeats the entire purpose of the drift job")
		s.Equal("false", drifted.outputs[step]["drift"])
	}

	// And the failure is legible in the log, which is what an operator opens
	// first.
	log := s.taskLog(driftJob.ID, drifted.run.ID, s.jobTaskIDByName(driftJob.ID, "drift-canary"))
	s.Contains(log, "drift detected", "the drift step's log should say what happened:\n%s", log)
}

// ---------------------------------------------------------------------------
// §9 #6: an empty plan is green in both forms
// ---------------------------------------------------------------------------

// TestInfraDeployEmptyPlanIsGreenInBothForms is design §9 scenario 6.
//
// Both forms have to be proven, because they fail differently. The container
// no-op form can regress into "apply ran Terraform anyway" (invisible: the run
// is still green), and the branch form can regress into "apply ran" or into
// "apply skipped and the run went red".
func (s *IntegrationTestSuite) TestInfraDeployEmptyPlanIsGreenInBothForms() {
	s.requireInfraLane()

	f := s.newInfraDeployFixture("empty-plan")
	alias := fmt.Sprintf("infra-empty-plan-%d", time.Now().UnixNano())
	job := s.applyDeployJob(f, alias, "stacks/** modules/**", threeStackDeploy())

	s.requireGreen(s.runDeploy(job, "run 1 (baseline)"), "run 1")

	// A comment-only edit moves each stack's fingerprint — so plan re-runs —
	// while changing nothing Terraform would act on. That is the only way to
	// reach a genuinely empty plan on a re-run: an unchanged tree is cached
	// before Terraform is ever invoked.
	f.EditFile("stacks/account/main.tf", "# a comment, and nothing else, has changed\n"+f.ReadFile("stacks/account/main.tf"))
	f.EditFile("stacks/app-web/main.tf", "# a comment, and nothing else, has changed\n"+f.ReadFile("stacks/app-web/main.tf"))

	second := s.runDeploy(job, "run 2 (comment-only edits)")
	s.requireGreen(second, "run 2: an empty plan must be green, not red")

	// The container no-op form (non-leaf): the apply step RAN and succeeded,
	// without invoking Terraform, and still published its outputs.
	s.requireStackStatuses(second, "run 2", map[string]string{
		"plan-account":  "succeeded",
		"apply-account": "succeeded",
		"plan-app-web":  "succeeded",
		// The branch form: the apply is skipped by the DAG, not run.
		"apply-app-web": "skipped",
		// Untouched stack stays cached, which keeps the comparison honest.
		"plan-network":  "cached",
		"apply-network": "cached",
	})

	accountSummary := second.outputs["plan-account"]["proposal_summary"]
	s.Require().NotEmpty(accountSummary, "plan-account emitted no summary")
	s.Contains(accountSummary, `"add":0`, "the comment-only edit should have produced an empty plan: %s", accountSummary)
	s.NotContains(second.outputs["plan-account"], "proposal_artifact",
		"an empty plan must name no artifact")

	applyLog := s.taskLog(job.ID, second.run.ID, s.jobTaskIDByName(job.ID, "apply-account"))
	s.Contains(applyLog, "not invoking terraform apply",
		"the non-leaf apply invoked Terraform for an empty plan")
	// The always-emit rule: a stack whose plan was empty is still the producer
	// its consumers read from, so its outputs must still be published.
	s.NotEmpty(second.outputs["apply-account"]["account_id"],
		"a no-op apply stopped publishing outputs; every consumer would see the stack as vanished")

	// The branch form's negative half: no branch marker was emitted at all.
	planLog := s.taskLog(job.ID, second.run.ID, s.jobTaskIDByName(job.ID, "plan-app-web"))
	s.NotContains(planLog, "##caesium::branch",
		"plan-app-web emitted a branch marker for an empty plan")
	s.NotContains(second.outputs["plan-app-web"], "proposal_artifact",
		"an empty plan must name no artifact")
}

// ---------------------------------------------------------------------------
// Fresh volumes are writable by the reagent images
// ---------------------------------------------------------------------------

// TestInfraFreshVolumesAreWritable runs the first deployment against empty
// storage without a prepare step. It exercises image ownership on Docker and
// Podman named volumes and pre-provisioned ownership on Kubernetes PVCs.
func (s *IntegrationTestSuite) TestInfraFreshVolumesAreWritable() {
	s.requireInfraLane()

	f := s.newInfraFreshVolumeFixture("fresh-volume")
	alias := fmt.Sprintf("infra-fresh-volume-%d", time.Now().UnixNano())

	// One stack is enough, and it is the cheapest shape that still touches all
	// three volumes: checkout writes /src, warm-cache writes /cache, and
	// plan-network writes its data directory and plan artifact under /state.
	// The apply step is included so /state is written by a second, separately
	// scheduled container as well.
	job := s.applyDeployJob(f, alias, "stacks/** modules/**", []deployStack{{Name: "network"}})

	run := s.runDeploy(job, "fresh volumes")
	if run.run.Status != "succeeded" {
		for _, task := range run.run.Tasks {
			if task.Error != "" {
				s.T().Logf("fresh-volume: task %s failed: %s", task.ID, task.Error)
			}
		}
		// The logs are the whole diagnosis here: a permission failure on a
		// fresh volume shows up as a bare "Permission denied" inside a role,
		// not as anything the status map can express.
		for _, step := range []string{"checkout", "warm-cache", "plan-network", "apply-network"} {
			s.T().Logf("fresh-volume: %s log:\n%s", step, s.taskLog(job.ID, run.run.ID, s.jobTaskIDByName(job.ID, step)))
		}
	}
	s.Require().Equal("succeeded", run.run.Status,
		"reagents must be able to write to fresh storage on %s; statuses: %v", s.engineType, run.statuses)

	// Each volume was actually written, so a green run cannot mean the steps
	// quietly did nothing.
	checkoutOut := run.outputs["checkout"]
	s.Require().NotNil(checkoutOut, "checkout emitted no output row")
	s.Equal("/src", checkoutOut["path"], "checkout staged the tree somewhere other than the src volume")
	s.NotEmpty(checkoutOut["commit"], "checkout published no commit")

	warmLog := s.taskLog(job.ID, run.run.ID, s.jobTaskIDByName(job.ID, "warm-cache"))
	s.NotContains(warmLog, "denied", "the warm step could not write the provider mirror:\n%s", warmLog)

	planOut := run.outputs["plan-network"]
	s.Require().NotNil(planOut, "plan-network emitted no output row")
	var artifact struct {
		Path string `json:"path"`
	}
	s.Require().NoError(json.Unmarshal([]byte(planOut[planOut["proposal_artifact"]]), &artifact))
	s.True(strings.HasPrefix(artifact.Path, "/state/"),
		"the plan artifact was not written to the state volume: %q", artifact.Path)
	s.NotEmpty(run.outputs["apply-network"]["vpc_id"], "apply-network published no outputs")
}

// ---------------------------------------------------------------------------
// One provider cache volume, two keyed CLI configurations
// ---------------------------------------------------------------------------

// keyedCacheManifest runs two deliberately incompatible provider sets through
// every tf-runner phase. network needs null+random; canary needs local. The
// warms are serialized so the second config is definitely present before
// either plan starts: if it clobbers the first slot, plan-network fails offline
// instead of letting this scenario pass on scheduling luck.
func (s *IntegrationTestSuite) keyedCacheManifest(
	f *infraDeployFixture,
	alias, hostNetworkState, hostCanaryState string,
) string {
	s.T().Helper()

	var b strings.Builder
	fmt.Fprintf(&b, `
apiVersion: v1
kind: Job
metadata:
  alias: %s%s
trigger:
  type: cron
  configuration:
    expression: "0 0 31 2 *"
volumes:
  - name: fixture
    source:
      %s
  - name: src
    source:
      %s
  - name: tfstate-network
    source:
      %s
  - name: tfstate-canary
    source:
      %s
  - name: tfcache
    source:
      %s
steps:
  - name: prepare
    image: alpine:3.23
    cache: false
    command: ["sh", "-c", "find /src -mindepth 1 -delete && echo cleared"]
    volumeMounts:
      - %s
    next: [checkout]

  - name: checkout
    image: %s
    cache: false
    dependsOn: [prepare]
    env:
      GIT_URL: "file:///fixture"
      GIT_REF: "main"
      GIT_SPARSE: "stacks/network/** modules/** drift/canary/**"
      DEST: "/src"
    volumeMounts:
      - %s
      - %s
    next: [warm-network]

  - name: warm-network
    image: %s
    cache: false
    dependsOn: [checkout]
    env:
      SRC: "/src/stacks/network"
      CACHE_DIR: "/cache"
      CACHE_KEY: "network"
    volumeMounts:
      - %s
      - %s
    next: [warm-canary]

  - name: warm-canary
    image: %s
    cache: false
    dependsOn: [warm-network]
    env:
      SRC: "/src/drift/canary"
      CACHE_DIR: "/cache"
      CACHE_KEY: "canary"
    volumeMounts:
      - %s
      - %s
    next: [plan-network, plan-canary]
`, alias, s.infraCacheMetadata(),
		s.infraVolumeSource(f.hostRepo),
		s.infraVolumeSource(f.hostSrc),
		s.infraVolumeSource(hostNetworkState),
		s.infraVolumeSource(hostCanaryState),
		s.infraVolumeSource(f.hostCache),
		s.infraVolumeMount("src", "/src", f.subPath("workspace", "src"), false),
		s.reagentImage("git-source"),
		s.infraVolumeMount("fixture", "/fixture", f.subPath("repo"), true),
		s.infraVolumeMount("src", "/src", f.subPath("workspace", "src"), false),
		s.reagentImage("tf-warm"),
		s.infraVolumeMount("src", "/src", f.subPath("workspace", "src"), true),
		s.infraVolumeMount("tfcache", "/cache", f.subPath("workspace", "cache"), false),
		s.reagentImage("tf-warm"),
		s.infraVolumeMount("src", "/src", f.subPath("workspace", "src"), true),
		s.infraVolumeMount("tfcache", "/cache", f.subPath("workspace", "cache"), false))

	type chain struct {
		name, root, stateVolume, stateSubPath, variable string
	}
	srcRO := s.infraVolumeMount("src", "/src", f.subPath("workspace", "src"), true)
	cacheRO := s.infraVolumeMount("tfcache", "/cache", f.subPath("workspace", "cache"), true)
	for _, stack := range []chain{
		{name: "network", root: "stacks/network", stateVolume: "tfstate-network", stateSubPath: f.subPath("workspace", "state", "keyed-network")},
		{name: "canary", root: "drift/canary", stateVolume: "tfstate-canary", stateSubPath: f.subPath("workspace", "state", "keyed-canary"), variable: `      TF_VAR_canary_path: "/state/canary.txt"`},
	} {
		stateRW := s.infraVolumeMount(stack.stateVolume, "/state", stack.stateSubPath, false)
		fmt.Fprintf(&b, `
  - name: plan-%[1]s
    image: %[2]s
    command: %[8]s
    cache: false
    dependsOn: [warm-canary]
    env:
      STACK_ROOT: "/src/%[3]s"
      TF_WORKSPACE: "default"
      CACHE_KEY: "%[1]s"
      ARTIFACT_DIR: "/state/artifacts"
      BACKEND_CONFIG: "path=/state/terraform.tfstate"
      CHECKPOINT_DISABLE: "1"
      HTTP_PROXY: "http://127.0.0.1:1"
      HTTPS_PROXY: "http://127.0.0.1:1"
%[4]s
    volumeMounts:
      - %[5]s
      - %[6]s
      - %[7]s
    next: [apply-%[1]s]

  - name: apply-%[1]s
    image: %[2]s
    command: %[9]s
    cache: false
    dependsOn: [plan-%[1]s]
    env:
      PLAN_STEP: "plan-%[1]s"
      STACK_ROOT: "/src/%[3]s"
      TF_WORKSPACE: "default"
      CACHE_KEY: "%[1]s"
      ARTIFACT_DIR: "/state/artifacts"
      BACKEND_CONFIG: "path=/state/terraform.tfstate"
      CHECKPOINT_DISABLE: "1"
      HTTP_PROXY: "http://127.0.0.1:1"
      HTTPS_PROXY: "http://127.0.0.1:1"
%[4]s
    volumeMounts:
      - %[5]s
      - %[6]s
      - %[7]s
    next: [drift-%[1]s]

  - name: drift-%[1]s
    image: %[2]s
    command: %[10]s
    cache: false
    dependsOn: [apply-%[1]s]
    env:
      STACK_ROOT: "/src/%[3]s"
      TF_WORKSPACE: "default"
      CACHE_KEY: "%[1]s"
      ARTIFACT_DIR: "/state/artifacts"
      BACKEND_CONFIG: "path=/state/terraform.tfstate"
      CHECKPOINT_DISABLE: "1"
      HTTP_PROXY: "http://127.0.0.1:1"
      HTTPS_PROXY: "http://127.0.0.1:1"
%[4]s
    volumeMounts:
      - %[5]s
      - %[6]s
      - %[7]s
`, stack.name, s.reagentImage("tf-runner"), stack.root, stack.variable, srcRO, stateRW, cacheRO,
			s.infraRunnerCommand("tf-plan"), s.infraRunnerCommand("tf-apply"), s.infraRunnerCommand("tf-drift"))
	}
	return b.String()
}

func mirrorKeyFromTerraformRC(rc string) (string, error) {
	const prefix = `path    = "/cache/providers/`
	start := strings.Index(rc, prefix)
	if start < 0 {
		return "", fmt.Errorf("terraformrc names no /cache/providers mirror")
	}
	rest := rc[start+len(prefix):]
	key, _, ok := strings.Cut(rest, `"`)
	if !ok || key == "" || strings.Contains(key, "/") {
		return "", fmt.Errorf("terraformrc carries an invalid mirror key %q", key)
	}
	return key, nil
}

// TestInfraKeyedProviderSetsShareOneCacheEndToEnd is #364's real-surface gate:
// a live server schedules the real tf-warm and tf-runner images, the second
// provider set lands on the same physical cache volume, and plan/apply/drift
// for both stacks initialize offline through their selected keyed config.
func (s *IntegrationTestSuite) TestInfraKeyedProviderSetsShareOneCacheEndToEnd() {
	s.requireInfraLane()

	f := s.newInfraDeployFixture("keyed-provider-cache")
	networkState := filepath.Join(f.state, "keyed-network")
	canaryState := filepath.Join(f.state, "keyed-canary")
	hostNetworkState := filepath.Join(f.hostState, "keyed-network")
	hostCanaryState := filepath.Join(f.hostState, "keyed-canary")
	for _, dir := range []string{networkState, canaryState} {
		s.prepareBindDirForReagent(dir)
	}

	alias := fmt.Sprintf("infra-keyed-cache-%d", time.Now().UnixNano())
	dir := s.writeJobManifest(s.keyedCacheManifest(f, alias, hostNetworkState, hostCanaryState))
	defer func() { _ = os.RemoveAll(dir) }()
	s.runCLI("job", "apply", "--path", dir, "--server", s.caesiumURL)
	job := s.requireJobByAlias(alias)
	run := s.runDeploy(job, "two keyed provider sets")
	s.requireGreen(run, "two keyed provider sets")

	for _, stack := range []string{"network", "canary"} {
		path := "/cache/" + stack + "/terraformrc"
		for _, phase := range []string{"plan", "apply", "drift"} {
			step := phase + "-" + stack
			s.Equal("succeeded", run.statuses[step], "%s did not execute successfully", step)
			log := s.taskLog(job.ID, run.run.ID, s.jobTaskIDByName(job.ID, step))
			s.Contains(log, "TF_CLI_CONFIG_FILE <- "+path,
				"%s did not inherit the CACHE_KEY-selected terraformrc", step)
			if phase == "plan" {
				// Fresh state directories force provider installation here. The
				// deliberately dead proxy above makes a direct registry fallback fail;
				// Terraform labels packages installed from the selected filesystem
				// mirror as unauthenticated.
				s.Contains(log, "(unauthenticated)",
					"%s did not install its providers from the selected filesystem mirror", step)
			}
		}
		s.Equal("terraform.plan.v1", run.outputs["plan-"+stack]["proposal_kind"],
			"%s never completed a real plan", stack)
		s.Equal("false", run.outputs["drift-"+stack]["drift"],
			"%s did not complete a clean refresh through its mirror", stack)
	}
	s.NotEmpty(run.outputs["apply-network"]["vpc_id"], "network apply published no output")
	s.Equal("/state/canary.txt", run.outputs["apply-canary"]["canary_path"])
	s.Require().FileExists(filepath.Join(canaryState, "canary.txt"))

	rcs := map[string]string{}
	mirrorKeys := map[string]string{}
	for _, slot := range []string{"network", "canary"} {
		data, err := os.ReadFile(filepath.Join(f.cache, slot, "terraformrc")) //nolint:gosec // fixture path.
		s.Require().NoError(err, "read %s terraformrc", slot)
		rcs[slot] = string(data)
		mirrorKeys[slot], err = mirrorKeyFromTerraformRC(string(data))
		s.Require().NoError(err, "%s terraformrc: %s", slot, data)
	}
	s.NotEqual(rcs["network"], rcs["canary"], "the second warm clobbered the first slot")
	s.NotEqual(mirrorKeys["network"], mirrorKeys["canary"], "the incompatible provider sets resolved to one mirror")
	if _, err := os.Stat(filepath.Join(f.cache, "terraformrc")); !os.IsNotExist(err) {
		s.Fail("keyed warms wrote the historical unkeyed config", "stat error: %v", err)
	}

	networkMirror := filepath.Join(f.cache, "providers", mirrorKeys["network"], "registry.terraform.io", "hashicorp")
	canaryMirror := filepath.Join(f.cache, "providers", mirrorKeys["canary"], "registry.terraform.io", "hashicorp")
	s.Require().DirExists(filepath.Join(networkMirror, "null"), "network mirror contains no null provider")
	s.Require().DirExists(filepath.Join(networkMirror, "random"), "network mirror contains no random provider")
	s.Require().DirExists(filepath.Join(canaryMirror, "local"), "canary mirror contains no local provider")
	if _, err := os.Stat(filepath.Join(networkMirror, "local")); !os.IsNotExist(err) {
		s.Fail("network slot was not provider-set-specific", "local provider stat error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(canaryMirror, "null")); !os.IsNotExist(err) {
		s.Fail("canary slot was not provider-set-specific", "null provider stat error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// §9 #11: a module nested two levels deep
// ---------------------------------------------------------------------------

// TestInfraDeployNestedModuleEditReAppliesItsUsers is design §9 scenario 11.
//
// modules/tags/inner is reached by a RELATIVE source two levels below each root
// module. `terraform modules -json` renders that call as {"key":"inner",
// "source":"./inner"} — a local name with no parent path and a source relative
// to a parent it never identifies — so a fingerprint built from it could not
// resolve the directory and would silently not cover it. Editing a file in
// there must move every consuming stack's fingerprint.
func (s *IntegrationTestSuite) TestInfraDeployNestedModuleEditReAppliesItsUsers() {
	s.requireInfraLane()

	f := s.newInfraDeployFixture("nested-module")
	alias := fmt.Sprintf("infra-nested-%d", time.Now().UnixNano())
	job := s.applyDeployJob(f, alias, "stacks/** modules/**", threeStackDeploy())

	s.requireGreen(s.runDeploy(job, "run 1 (baseline)"), "run 1")

	f.EditFile("modules/tags/inner/main.tf", `variable "stack" {
  type        = string
  description = "Name of the stack these tags belong to."
}

output "base_tags" {
  value = {
    managed_by = "caesium"
    stack      = var.stack
    tier       = "nested-edit"
  }
}
`)

	second := s.runDeploy(job, "run 2 (modules/tags/inner edited)")
	s.requireGreen(second, "run 2")
	// All three stacks call modules/tags, so all three must re-run. The
	// discriminating half of this pair is scenario #3 above, where editing
	// modules/vpc leaves account cached: together they show the fingerprint
	// tracks the real module graph rather than "anything under modules/".
	s.requireStackStatuses(second, "run 2: editing a two-level-nested module must re-run every stack that uses it", map[string]string{
		"plan-network": "succeeded", "apply-network": "succeeded",
		"plan-account": "succeeded", "apply-account": "succeeded",
		"plan-app-web": "succeeded", "apply-app-web": "succeeded",
	})
	s.Contains(second.outputs["apply-account"]["account_tags"], "nested-edit",
		"the nested module's new value did not reach the applied stack")
}

// TestInfraDeployMatchedPartitions exercises the actual tf-discover marker,
// scheduler, scalar proposal and digest handoff, and local backend isolation.
func (s *IntegrationTestSuite) TestInfraDeployMatchedPartitions() {
	s.requireInfraLane()
	f := s.newInfraDeployFixture("matched")
	alias := fmt.Sprintf("infra-matched-%d", time.Now().UnixNano())
	var b strings.Builder
	// These roots are independent. Leave stacks.yaml and app-web (which
	// requires imports from a completed apply) out of the checkout.
	s.writePipelinePreamble(&b, f, alias, "stacks/network/** stacks/account/** modules/**")
	fmt.Fprintf(&b, `
  - name: discover
    image: %s
    dependsOn: [checkout]
    cache: false
    env:
      SCAN_ROOT: "/src/stacks"
    volumeMounts:
      - %s
`, s.reagentImage("tf-discover"), s.infraVolumeMount("src", "/src", f.subPath("workspace", "src"), true))
	for _, phase := range []string{"plan", "apply"} {
		deps, match, extra := "discover, warm-cache", "", ""
		if phase == "apply" {
			deps, match, extra = "discover, plan", ", matchFrom: plan", "      PLAN_STEP: plan\n"
		}
		fmt.Fprintf(&b, `
  - name: %s
    image: %s
    command: %s
    dependsOn: [%s]
    fanOut: {from: discover, maxPartitions: 8, onEmpty: fail%s}
    cache: {version: 1, chain: values}
    env:
      SCAN_ROOT: "/src/stacks"
      PARTITION_STATE_DIR: "/state"
      TF_CLI_CONFIG_FILE: "/cache/terraformrc"
%s`, phase, s.reagentImage("tf-runner"), s.infraRunnerCommand("tf-"+phase), deps, match, extra)
		s.writeRunnerMounts(&b, f)
	}
	dir := s.writeJobManifest(b.String())
	defer func() { _ = os.RemoveAll(dir) }()
	s.runCLI("job", "apply", "--path", dir, "--server", s.caesiumURL)
	job := s.requireJobByAlias(alias)
	check := func(label, accountStatus string) {
		r := s.runDeploy(job, label)
		s.requireGreen(r, label)
		for _, phase := range []string{"plan", "apply"} {
			statuses := map[string]string{}
			for _, part := range s.listPartitions(job.ID, r.run.ID, s.jobTaskIDByName(job.ID, phase)) {
				statuses[part.Value] = part.Status
			}
			s.Equal(map[string]string{"account": accountStatus, "network": "succeeded"}, statuses, "%s %s", label, phase)
		}
	}
	check("baseline", "succeeded")
	for key, want := range map[string]string{"account": "account_id", "network": "vpc_id"} {
		unit := filepath.Join(f.state, fmt.Sprintf("%x", sha256.Sum256([]byte(key))))
		raw, err := os.ReadFile(filepath.Join(unit, "terraform.tfstate"))
		s.Require().NoError(err)
		var state struct {
			Outputs map[string]json.RawMessage `json:"outputs"`
		}
		s.Require().NoError(json.Unmarshal(raw, &state))
		_, ok := state.Outputs[want]
		s.True(ok, "wrong state for %s, missing %s", key, want)
		s.FileExists(filepath.Join(unit, "artifacts", "tf.plan"))
	}
	f.EditFile("modules/vpc/main.tf", s.editedVPCModule(f))
	check("network change", "cached")
}

// The plant's plan must observe the account's completed apply on a cold run.
// Each root owns its backend path. Both groups share one read-only checkout.
func (s *IntegrationTestSuite) TestInfraDeployScopedPartitions() {
	s.requireInfraLane()
	f := s.newInfraDeployFixture("scoped")
	alias := fmt.Sprintf("infra-scoped-%d", time.Now().UnixNano())
	for _, key := range []string{"network", "account"} {
		path := "stacks/" + key + "/versions.tf"
		f.EditFile(path, strings.Replace(f.ReadFile(path), "terraform.tfstate", "/state/"+key+".tfstate", 1))
	}
	f.EditFile("stacks/plant/main.tf", `
terraform {
  backend "local" {
    path = "/state/plant.tfstate"
  }
}
output "account" {
  value = jsondecode(file("/state/account.tfstate")).outputs.account_id.value
}
`)
	f.EditFile("stacks/base.yaml", "stacks: [{name: account}, {name: network}]\n")
	f.EditFile("stacks/plants.yaml", "stacks: [{name: plant}]\n")
	var b strings.Builder
	s.writePipelinePreamble(&b, f, alias, "stacks/** modules/**")
	for _, group := range []string{"base", "plants"} {
		discover := "discover-" + group
		plan := "plan-" + group
		fmt.Fprintf(&b, `
  - name: %s
    image: %s
    dependsOn: [checkout]
    cache: false
    env: {SCAN_ROOT: /src/stacks, STACKS_FILE: %s.yaml}
    volumeMounts:
      - %s
`, discover, s.reagentImage("tf-discover"), group, s.infraVolumeMount("src", "/src", f.subPath("workspace", "src"), true))
		for _, phase := range []string{"plan", "apply"} {
			deps, match, extra := discover+", warm-cache", "", ""
			if phase == "apply" {
				deps, match, extra = discover+", "+plan, ", matchFrom: "+plan, "      PLAN_STEP: "+plan+"\n"
			} else if group == "plants" {
				deps += ", apply-base"
			}
			fmt.Fprintf(&b, `
  - name: %s-%s
    image: %s
    command: %s
    dependsOn: [%s]
    fanOut: {from: %s, maxPartitions: 8, onEmpty: fail%s}
    cache: false
    env:
      SCAN_ROOT: /src/stacks
      PARTITION_ARTIFACT_DIR: /state/work
      TF_CLI_CONFIG_FILE: /cache/terraformrc
%s`, phase, group, s.reagentImage("tf-runner"), s.infraRunnerCommand("tf-"+phase), deps, discover, match, extra)
			s.writeRunnerMounts(&b, f)
		}
	}
	dir := s.writeJobManifest(b.String())
	defer func() { _ = os.RemoveAll(dir) }()
	s.runCLI("job", "apply", "--path", dir, "--server", s.caesiumURL)
	job := s.requireJobByAlias(alias)
	r := s.runDeploy(job, "scoped")
	s.requireGreen(r, "scoped")
	for group, keys := range map[string][]string{"base": {"network", "account"}, "plants": {"plant"}} {
		var got []string
		for _, part := range s.listPartitions(job.ID, r.run.ID, s.jobTaskIDByName(job.ID, "apply-"+group)) {
			got = append(got, part.Value)
			s.Equal("succeeded", part.Status)
		}
		s.ElementsMatch(keys, got)
		for _, key := range keys {
			dir := filepath.Join(f.state, "work", fmt.Sprintf("%x", sha256.Sum256([]byte(key))), "artifacts")
			s.FileExists(filepath.Join(dir, "tf.plan"))
			s.FileExists(filepath.Join(dir, "tfdata", "terraform.tfstate"))
			s.FileExists(filepath.Join(f.state, key+".tfstate"))
		}
	}
	raw, err := os.ReadFile(filepath.Join(f.state, "plant.tfstate"))
	s.Require().NoError(err)
	s.Contains(string(raw), "acct-000000000001")
}

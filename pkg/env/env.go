package env

import (
	"errors"
	"fmt"
	"math"
	"net"
	"runtime"
	"strings"
	"time"

	"github.com/caesium-cloud/caesium/internal/authmode"
	"github.com/caesium-cloud/caesium/pkg/dbtrace"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/kelseyhightower/envconfig"
)

var variables = new(Environment)

// SetRunQueueConsumerEnabled flips the cached run-queue consumer flags.
// It does not reprocess the environment, so a test can turn the consumer on
// or off without applying every other default. restore puts the previous
// values back on the same cached value.
func SetRunQueueConsumerEnabled(enabled bool) (restore func()) {
	current := variables
	prevEnabled := current.RunQueueEnabled
	prevDequeuer := current.RunQueueDequeuerEnabled
	current.RunQueueEnabled = enabled
	current.RunQueueDequeuerEnabled = enabled
	return func() {
		current.RunQueueEnabled = prevEnabled
		current.RunQueueDequeuerEnabled = prevDequeuer
	}
}

// Process the environment variables set for caesium.
// The connector file is not read here. Every command calls Process, including
// caesium version. caesium start loads the file after this gate has passed.
func Process() error {
	next := &Environment{MaxParallelTasks: runtime.NumCPU()}

	if err := envconfig.Process("caesium", next); err != nil {
		// envconfig's ParseError echoes the offending value. The registry
		// credential mapping may hold a literal credential by mistake, a git
		// source may carry inline auth (password, SSH key, passphrase), and a
		// git write credential may carry its token, so for these report the key
		// and cause without the value.
		perr, ok := errors.AsType[*envconfig.ParseError](err)
		if ok && (perr.KeyName == "CAESIUM_REGISTRY_AUTH" || perr.KeyName == "CAESIUM_JOBDEF_GIT_SOURCES" || perr.KeyName == "CAESIUM_GIT_WRITE_CREDENTIALS") {
			return fmt.Errorf("failed to process environment variables: %s: %w", perr.KeyName, perr.Err)
		}
		return fmt.Errorf("failed to process environment variables: %w", err)
	}
	variables = next
	if err := validate(); err != nil {
		return err
	}

	// set the log level and console ring buffer behavior
	if err := log.SetLevel(variables.LogLevel); err != nil {
		return fmt.Errorf("failed to set log level: %w", err)
	}
	if err := log.SetConsoleLevel(variables.LogConsoleLevel); err != nil {
		return fmt.Errorf("failed to set log console level: %w", err)
	}
	log.SetConsoleEnabled(variables.LogConsoleEnabled)
	dbtrace.SetEnabled(variables.DBTraceEnabled)

	return nil
}

func validate() error {
	dbType := strings.ToLower(strings.TrimSpace(variables.DatabaseType))
	if variables.DatabaseShards < 1 {
		return fmt.Errorf("CAESIUM_DATABASE_SHARDS must be greater than or equal to 1")
	}
	if variables.DatabaseShards > 1 && dbType != "" && dbType != "internal" && dbType != "dqlite" {
		return fmt.Errorf("CAESIUM_DATABASE_SHARDS greater than 1 requires CAESIUM_DATABASE_TYPE=internal")
	}
	if dbType == "" || dbType == "internal" || dbType == "dqlite" {
		if variables.DatabaseVoters < 3 || variables.DatabaseVoters%2 == 0 {
			return fmt.Errorf("CAESIUM_DATABASE_VOTERS must be an odd number greater than or equal to 3")
		}
		if variables.DatabaseStandbys < 0 {
			return fmt.Errorf("CAESIUM_DATABASE_STANDBYS must be greater than or equal to 0")
		}
		if err := ValidateDatabaseSnapshotParams(variables.DatabaseSnapshotThreshold, variables.DatabaseSnapshotTrailing); err != nil {
			return err
		}
	}

	switch strings.ToLower(strings.TrimSpace(variables.WakeupFanoutMode)) {
	case "", "full", "gossip":
	default:
		return fmt.Errorf("CAESIUM_WAKEUP_FANOUT_MODE must be one of: full, gossip")
	}
	contractMode := strings.ToLower(strings.TrimSpace(variables.ContractEnforcement))
	switch contractMode {
	case "", "warn", "fail":
	default:
		return fmt.Errorf("CAESIUM_CONTRACT_ENFORCEMENT must be one of: \"\", warn, fail")
	}
	if contractMode != "" && variables.ContractDeprecationWindow <= 0 {
		return fmt.Errorf("CAESIUM_CONTRACT_DEPRECATION_WINDOW must be greater than 0")
	}

	// Agent-in-the-loop master gate (D1 security precondition). Caesium defaults
	// to CAESIUM_AUTH_MODE=none, which attaches NO auth middleware at all — every
	// route becomes an unauthenticated request. The tier-3 approval routes
	// (POST /v1/incidents/:id/approvals/:approval_id/{approve,reject}) and the
	// agent tool surface must never be reachable without authentication, or the
	// agent container itself (which has network reach to the API) could approve
	// its own proposal. So the master gate refuses to enable the feature unless an
	// authentication mode is active (api-key or any SSO provider). This keeps the
	// design invariant "tier 3 always terminates at a human" true.
	if variables.FanOutMaxPartitions < 1 {
		return fmt.Errorf("CAESIUM_FANOUT_MAX_PARTITIONS must be greater than or equal to 1")
	}

	if variables.ResourceStatsEnabled && variables.ResourceStatsSampleInterval <= 0 {
		return fmt.Errorf("CAESIUM_RESOURCE_STATS_SAMPLE_INTERVAL must be greater than 0")
	}

	if variables.AgentRemediationEnabled {
		if !authmode.Active(variables.AuthMode, variables.SSOEnabled()) {
			return fmt.Errorf("CAESIUM_AGENT_REMEDIATION_ENABLED requires an active authentication mode: set CAESIUM_AUTH_MODE=api-key or enable an SSO provider so the tier-3 approval routes are not reachable without authentication")
		}
	}

	if err := validateConnectorGate(); err != nil {
		return err
	}

	if err := validateAuthPolicyFile(); err != nil {
		return err
	}

	if err := validateAuthCLIKeyTTL(); err != nil {
		return err
	}

	if err := validateAuthGroupRefresh(); err != nil {
		return err
	}
	if err := variables.GitWriteCredentials.Validate(); err != nil {
		return err
	}

	if err := validatePprof(); err != nil {
		return err
	}

	return nil
}

func validatePprof() error {
	if variables.MutexProfileFraction < 0 {
		return errors.New("CAESIUM_MUTEX_PROFILE_FRACTION must be greater than or equal to 0")
	}
	if variables.BlockProfileRate < 0 {
		return errors.New("CAESIUM_BLOCK_PROFILE_RATE must be greater than or equal to 0")
	}
	addr := strings.TrimSpace(variables.PprofAddr)
	if addr == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || strings.TrimSpace(port) == "" {
		return fmt.Errorf("CAESIUM_PPROF_ADDR must be a valid host:port address: %q", addr)
	}
	if !variables.PprofAllowNonLoopback && !isLoopbackHost(host) {
		return fmt.Errorf("CAESIUM_PPROF_ADDR (%q) must bind a loopback address unless CAESIUM_PPROF_ALLOW_NON_LOOPBACK=true", addr)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validateAuthGroupRefresh checks the group refresh settings
// (identity-and-access §11.1). The maximum staleness is unconditional, so
// none of them can be turned off: each is positive, a refresh ends well
// before the next one is due, and the bound is never shorter than the
// interval.
func validateAuthGroupRefresh() error {
	switch {
	case variables.AuthGroupRefreshInterval <= 0:
		return errors.New("CAESIUM_AUTH_GROUP_REFRESH_INTERVAL must be greater than 0")
	case variables.AuthGroupMaxStaleness < variables.AuthGroupRefreshInterval:
		return errors.New("CAESIUM_AUTH_GROUP_MAX_STALENESS must be at least CAESIUM_AUTH_GROUP_REFRESH_INTERVAL")
	case variables.AuthGroupRefreshTimeout <= 0:
		return errors.New("CAESIUM_AUTH_GROUP_REFRESH_TIMEOUT must be greater than 0")
	case variables.AuthGroupRefreshTimeout >= variables.AuthGroupRefreshInterval:
		return errors.New("CAESIUM_AUTH_GROUP_REFRESH_TIMEOUT must be shorter than CAESIUM_AUTH_GROUP_REFRESH_INTERVAL")
	case variables.AuthSAMLSessionAbsoluteTTL <= 0:
		return errors.New("CAESIUM_AUTH_SAML_SESSION_ABSOLUTE_TTL must be greater than 0")
	}
	return nil
}

// MaxAuthCLIKeyTTL is the longest lifetime CAESIUM_AUTH_CLI_KEY_TTL may give
// a user-bound API key (identity-and-access E4); internal/auth.MaxUserKeyTTL
// enforces the same bound at mint time.
const MaxAuthCLIKeyTTL = 7 * 24 * time.Hour

// validateAuthCLIKeyTTL bounds the user-bound key lifetime: every such key
// expires, and never later than MaxAuthCLIKeyTTL after it is minted.
func validateAuthCLIKeyTTL() error {
	if variables.AuthCLIKeyTTL <= 0 {
		return errors.New("CAESIUM_AUTH_CLI_KEY_TTL must be greater than 0")
	}
	if variables.AuthCLIKeyTTL > MaxAuthCLIKeyTTL {
		return fmt.Errorf("CAESIUM_AUTH_CLI_KEY_TTL must be at most %s (7 days)", MaxAuthCLIKeyTTL)
	}
	return nil
}

// validateAuthPolicyFile checks the policy file settings without reading the
// file; caesium start loads and validates it. A non-positive interval would
// panic the poller's ticker, so it fails configuration before anything starts.
// With no file set, the interval is ignored.
func validateAuthPolicyFile() error {
	if strings.TrimSpace(variables.AuthPolicyFile) == "" {
		return nil
	}
	if strings.TrimSpace(variables.AuthRoleMapping) != "" {
		return errors.New("CAESIUM_AUTH_POLICY_FILE and CAESIUM_AUTH_ROLE_MAPPING are both set: move the role mapping into the policy file's bindings and unset CAESIUM_AUTH_ROLE_MAPPING")
	}
	if variables.AuthPolicyReloadInterval <= 0 {
		return errors.New("CAESIUM_AUTH_POLICY_RELOAD_INTERVAL must be greater than 0 when CAESIUM_AUTH_POLICY_FILE is set")
	}
	return nil
}

// validateConnectorGate checks the connector switch without reading the file.
// caesium start loads the file after Process returns.
func validateConnectorGate() error {
	if !variables.ConnectorsEnabled {
		return nil
	}
	mode := strings.ToLower(strings.TrimSpace(variables.AuthMode))
	if mode != "api-key" && !variables.SSOEnabled() {
		return errors.New("CAESIUM_CONNECTORS_ENABLED requires an active authentication mode: set CAESIUM_AUTH_MODE=api-key or enable an SSO provider")
	}
	if strings.TrimSpace(variables.ConnectorsConfigFile) == "" {
		return errors.New("CAESIUM_CONNECTORS_CONFIG_FILE is required when CAESIUM_CONNECTORS_ENABLED=true")
	}
	return nil
}

// Raft snapshot parameters for the embedded dqlite node. dqlite keeps every
// retained Raft log entry in memory as well as on disk: an entry is released
// only once a snapshot is taken and the entry falls more than the trailing
// amount behind it. Between snapshots a node therefore holds between Trailing
// and Trailing+Threshold entries (on restart it loads everything retained on
// disk), and each entry is one committed transaction's WAL pages.
//
// dqlite's own defaults (threshold 1024, trailing 8192) bound that at 9,216
// entries: about 1.26 GB at the 137 KB catalog-write entries the F2 lifecycle
// qualification measured, where the retained log (up to 784 MB observed) plus
// a ~150 MB process base drove a voter to its 1Gi cgroup limit. Trailing 2048
// bounds it at 3,072 entries (about 421 MB at 137 KB) and also bounds the
// segment files kept on the data volume. The threshold stays at dqlite's
// default, so snapshot frequency (a full copy of the database every Threshold
// entries) is unchanged. The cost of a smaller trailing log is that a follower
// more than Trailing entries behind the leader's last snapshot is caught up by
// a full snapshot install instead of by log replication.
//
// The Environment default tags for DatabaseSnapshotThreshold/Trailing repeat
// these values (TestProcess pins them together).
const (
	DefaultDatabaseSnapshotThreshold = 1024
	DefaultDatabaseSnapshotTrailing  = 2048

	// minDatabaseSnapshotTrailing mirrors dqlite_node_set_snapshot_params_v2,
	// which rejects a trailing amount below 4.
	minDatabaseSnapshotTrailing = 4
)

// ValidateDatabaseSnapshotParams checks CAESIUM_DATABASE_SNAPSHOT_THRESHOLD and
// CAESIUM_DATABASE_SNAPSHOT_TRAILING against the constraints dqlite enforces
// when the node starts, so a bad value fails configuration instead of dqlite
// startup. Trailing must be at least the threshold: dqlite requires it so the
// data since the second-to-last snapshot can still be recovered from the log if
// the last snapshot is unusable.
func ValidateDatabaseSnapshotParams(threshold, trailing int) error {
	if threshold < 1 || int64(threshold) > math.MaxUint32 {
		return fmt.Errorf("CAESIUM_DATABASE_SNAPSHOT_THRESHOLD must be between 1 and %d", uint64(math.MaxUint32))
	}
	if trailing < minDatabaseSnapshotTrailing || int64(trailing) > math.MaxUint32 {
		return fmt.Errorf("CAESIUM_DATABASE_SNAPSHOT_TRAILING must be between %d and %d", minDatabaseSnapshotTrailing, uint64(math.MaxUint32))
	}
	if trailing < threshold {
		return fmt.Errorf("CAESIUM_DATABASE_SNAPSHOT_TRAILING (%d) must be greater than or equal to CAESIUM_DATABASE_SNAPSHOT_THRESHOLD (%d)", trailing, threshold)
	}
	return nil
}

// Variables returns the processed environment variables.
func Variables() Environment {
	return *variables
}

// Environment defines the environment variables used
// by caesium.
type Environment struct {
	LogLevel          string `default:"info" split_words:"true"`
	LogFormat         string `default:"json" split_words:"true"`
	LogConsoleEnabled bool   `default:"true" split_words:"true"`
	LogConsoleLevel   string `envconfig:"LOG_CONSOLE_LEVEL" default:""`
	DBTraceEnabled    bool   `envconfig:"DB_TRACE_ENABLED" default:"false"`
	// PprofAddr optionally binds a dedicated net/http/pprof listener (for
	// example "127.0.0.1:6060"). Non-loopback binds are rejected unless
	// PprofAllowNonLoopback is also true.
	PprofAddr             string `envconfig:"PPROF_ADDR" default:""`
	PprofAllowNonLoopback bool   `envconfig:"PPROF_ALLOW_NON_LOOPBACK" default:"false"`
	MutexProfileFraction  int    `envconfig:"MUTEX_PROFILE_FRACTION" default:"0"`
	BlockProfileRate      int    `envconfig:"BLOCK_PROFILE_RATE" default:"0"`
	Port                  int    `default:"8080"`
	DockerHost            string `default:"" split_words:"true"`
	// DockerSubpathHelperImage is the image the docker engine uses for the
	// short-lived helper container that creates a VolumeMount.SubPath
	// sub-directory before a step mounts it (internal/atom/docker's
	// ensureVolumeSubPath). Defaults to the repo's pinned alpine:3.25 reference
	// (internal/guardrails/guardrails_test.go); override it for an
	// air-gapped or private-registry-only install so the helper never needs
	// to reach Docker Hub.
	DockerSubpathHelperImage string   `envconfig:"DOCKER_SUBPATH_HELPER_IMAGE" default:"alpine:3.25"`
	KubernetesConfig         string   `default:"" split_words:"true"`
	KubernetesNamespace      string   `default:"default" split_words:"true"`
	PodmanURI                string   `default:"" split_words:"true"`
	NodeAddress              string   `default:"127.0.0.1:9001" split_words:"true"`
	NodeLabels               string   `default:"" split_words:"true"`
	DatabaseNodes            []string `default:"" split_words:"true"`
	// DatabaseBootstrapPeers lists the other members a node would have. A node
	// with an empty data directory and no DatabaseNodes seeds probes them for
	// a bounded window and joins their cluster if any answers, instead of
	// bootstrapping a new one (#582). The Helm chart sets it for ordinal 0.
	DatabaseBootstrapPeers         []string      `default:"" split_words:"true"`
	APIExternalURL                 string        `envconfig:"API_EXTERNAL_URL" default:""`
	DatabasePath                   string        `default:"/var/lib/caesium/dqlite" split_words:"true"`
	DatabaseType                   string        `default:"internal" split_words:"true"`
	DatabaseDSN                    string        `default:"host=postgres user=postgres password=postgres dbname=caesium port=5432 sslmode=disable" split_words:"true"`
	DatabaseMaxOpenConns           int           `default:"4" split_words:"true"`
	DatabaseMaxIdleConns           int           `default:"2" split_words:"true"`
	BackupSocket                   string        `split_words:"true"`
	BackupKeyFile                  string        `split_words:"true"`
	BackupSchedule                 string        `split_words:"true"`
	BackupDestination              string        `split_words:"true"`
	BackupKeep                     int           `default:"7" split_words:"true"`
	DatabaseShards                 int           `default:"1" split_words:"true"`
	DatabaseVoters                 int           `default:"3" split_words:"true"`
	DatabaseStandbys               int           `default:"3" split_words:"true"`
	DatabaseSnapshotThreshold      int           `default:"1024" split_words:"true"`
	DatabaseSnapshotTrailing       int           `default:"2048" split_words:"true"`
	DatabaseConsoleEnabled         bool          `default:"false" split_words:"true"`
	ManualTriggerAPIKey            string        `envconfig:"MANUAL_TRIGGER_API_KEY" default:""`
	EventIngestAPIKey              string        `envconfig:"EVENT_INGEST_API_KEY" default:""`
	MaxParallelTasks               int           `split_words:"true"`
	TaskFailurePolicy              string        `default:"halt" split_words:"true"`
	TaskTimeout                    time.Duration `default:"0" split_words:"true"`
	ExecutionMode                  string        `default:"local" split_words:"true"`
	WorkerEnabled                  bool          `default:"true" split_words:"true"`
	WorkerPollInterval             time.Duration `default:"15s" split_words:"true"`
	WorkerReclaimInterval          time.Duration `default:"30s" split_words:"true"`
	WorkerLeaseTTL                 time.Duration `default:"5m" split_words:"true"`
	WorkerLeaseRenewInterval       time.Duration `default:"0" split_words:"true"`
	WorkerPoolSize                 int           `default:"4" split_words:"true"`
	WorkerIsolationV1Disabled      bool          `envconfig:"WORKER_ISOLATION_V1_DISABLED" default:"false"`
	ShutdownGracePeriod            time.Duration `envconfig:"SHUTDOWN_GRACE_PERIOD" default:"30s"`
	InternalWakeupToken            string        `default:"" split_words:"true"`
	WakeupFanoutMode               string        `default:"full" split_words:"true"`
	AtomPollInterval               time.Duration `default:"1s" split_words:"true"`
	ResourceStatsEnabled           bool          `envconfig:"RESOURCE_STATS_ENABLED" default:"false"`
	ResourceStatsSampleInterval    time.Duration `envconfig:"RESOURCE_STATS_SAMPLE_INTERVAL" default:"10s"`
	JobdefGitEnabled               bool          `envconfig:"JOBDEF_GIT_ENABLED" default:"false"`
	JobdefGitOnce                  bool          `envconfig:"JOBDEF_GIT_ONCE" default:"false"`
	JobdefGitInterval              time.Duration `envconfig:"JOBDEF_GIT_INTERVAL" default:"1m"`
	JobdefGitSources               GitSources    `envconfig:"JOBDEF_GIT_SOURCES"`
	JobdefSecretsEnableEnv         bool          `envconfig:"JOBDEF_SECRETS_ENABLE_ENV" default:"true"`
	JobdefSecretsEnableKubernetes  bool          `envconfig:"JOBDEF_SECRETS_ENABLE_KUBERNETES" default:"false"`
	JobdefSecretsKubeConfig        string        `envconfig:"JOBDEF_SECRETS_KUBECONFIG"`
	JobdefSecretsKubeNamespace     string        `envconfig:"JOBDEF_SECRETS_KUBE_NAMESPACE" default:"default"`
	JobdefSecretsVaultAddress      string        `envconfig:"JOBDEF_SECRETS_VAULT_ADDRESS"`
	JobdefSecretsVaultToken        string        `envconfig:"JOBDEF_SECRETS_VAULT_TOKEN"`
	JobdefSecretsVaultNamespace    string        `envconfig:"JOBDEF_SECRETS_VAULT_NAMESPACE"`
	JobdefSecretsVaultCACert       string        `envconfig:"JOBDEF_SECRETS_VAULT_CA_CERT"`
	JobdefSecretsVaultSkipVerify   bool          `envconfig:"JOBDEF_SECRETS_VAULT_SKIP_VERIFY" default:"false"`
	JobdefSecretsIdentityHMACKeys  string        `envconfig:"JOBDEF_SECRETS_IDENTITY_HMAC_KEYS" default:""`
	JobdefSecretsIdentityHMACKeyID string        `envconfig:"JOBDEF_SECRETS_IDENTITY_HMAC_KEY_ID" default:""`
	CacheEnabled                   bool          `default:"false" split_words:"true"`
	CacheTTL                       time.Duration `default:"24h" split_words:"true"`
	CachePruneInterval             time.Duration `default:"1h" split_words:"true"`
	CacheMaxEntries                int           `default:"10000" split_words:"true"`
	// CachePinDigests is the global default for resolving image tags to content
	// digests and folding the digest (not the mutable tag) into the cache key.
	// Off by default so steady-state runs pay no registry round-trip; a job or
	// step may opt in via cache.pinDigests. When on, a tag that moves to a new
	// digest produces a cache miss instead of a stale hit.
	CachePinDigests bool `envconfig:"CACHE_PIN_DIGESTS" default:"false"`
	// CacheDigestTTL bounds how long a resolved tag->digest mapping is reused
	// before it is re-resolved. Short by design so steady-state runs avoid the
	// registry round-trip while a moving tag is still detected promptly.
	CacheDigestTTL time.Duration `envconfig:"CACHE_DIGEST_TTL" default:"5m"`
	// RegistryAuth maps registry hosts to the secret:// reference holding their
	// pull credentials (`host=secret://...,host=secret://...`). The image digest
	// resolver (cache.pinDigests) uses them to authenticate its manifest lookups
	// on every engine and Docker's pull-to-resolve fallback; unmapped registries
	// are probed anonymously. See RegistryAuth for the exact syntax.
	RegistryAuth RegistryAuth `envconfig:"REGISTRY_AUTH"`
	// OutputRefMaxBytes bounds the payload size a step may reference via the
	// ##caesium::output-ref large-object protocol, checked against the size the
	// producer reports in the reference marker. 0 (the default) means unbounded —
	// the reference itself is tiny (path + digest) and never enters dqlite, so
	// this is an operator guard against a runaway producer pinning arbitrarily
	// large BYO storage, not a correctness control. A reference whose reported
	// size exceeds this is rejected and the step's other outputs still apply.
	OutputRefMaxBytes ByteSize `envconfig:"OUTPUT_REF_MAX_BYTES" default:"0"`
	// FanOutMaxPartitions is the server hard cap on partitions a producer may
	// emit. The effective cap for a step is min(fanOut.maxPartitions, this).
	// Overflow fails the producing task; the list is never truncated.
	FanOutMaxPartitions            int           `envconfig:"FANOUT_MAX_PARTITIONS" default:"1024"`
	OpenLineageEnabled             bool          `envconfig:"OPEN_LINEAGE_ENABLED" default:"false"`
	OpenLineageTransport           string        `envconfig:"OPEN_LINEAGE_TRANSPORT" default:"http"`
	OpenLineageURL                 string        `envconfig:"OPEN_LINEAGE_URL" default:""`
	OpenLineageNamespace           string        `envconfig:"OPEN_LINEAGE_NAMESPACE" default:"caesium"`
	OpenLineageHeaders             string        `envconfig:"OPEN_LINEAGE_HEADERS" default:""`
	OpenLineageFilePath            string        `envconfig:"OPEN_LINEAGE_FILE_PATH" default:"/var/lib/caesium/lineage.ndjson"`
	OpenLineageTimeout             time.Duration `envconfig:"OPEN_LINEAGE_TIMEOUT" default:"5s"`
	OpenLineageRetryAttempts       uint          `envconfig:"OPEN_LINEAGE_RETRY_ATTEMPTS" default:"3"`
	WebhookMaxBodySize             ByteSize      `envconfig:"WEBHOOK_MAX_BODY_SIZE" default:"1MB"`
	WebhookRateLimitPerMinute      int           `envconfig:"WEBHOOK_RATE_LIMIT_PER_MINUTE" default:"120"`
	WebhookRateLimitBurst          int           `envconfig:"WEBHOOK_RATE_LIMIT_BURST" default:"20"`
	EventRetention                 time.Duration `envconfig:"EVENT_RETENTION" default:"168h"`
	WebhookEventRetention          time.Duration `envconfig:"WEBHOOK_EVENT_RETENTION" default:"168h"`
	MaxTriggerDepth                int           `envconfig:"MAX_TRIGGER_DEPTH" default:"10"`
	RateLimitPrunerEnabled         bool          `envconfig:"RATE_LIMIT_PRUNER_ENABLED" default:"false"`
	RateLimitPruneInterval         time.Duration `envconfig:"RATE_LIMIT_PRUNE_INTERVAL" default:"1m"`
	RunQueueEnabled                bool          `envconfig:"RUN_QUEUE_ENABLED" default:"false"`
	RunQueueDequeuerEnabled        bool          `envconfig:"RUN_QUEUE_DEQUEUER_ENABLED" default:"false"`
	RunQueueDequeueInterval        time.Duration `envconfig:"RUN_QUEUE_DEQUEUE_INTERVAL" default:"1s"`
	RunQueueClaimStaleAfter        time.Duration `envconfig:"RUN_QUEUE_CLAIM_STALE_AFTER" default:"2m"`
	RunQueueMaxDepth               int           `envconfig:"RUN_QUEUE_MAX_DEPTH" default:"100"`
	FreshnessEnabled               bool          `envconfig:"FRESHNESS_ENABLED" default:"false"`
	FreshnessEvalInterval          time.Duration `envconfig:"FRESHNESS_EVAL_INTERVAL" default:"1m"`
	FreshnessMaxDerivationsPerTick int           `envconfig:"FRESHNESS_MAX_DERIVATIONS_PER_TICK" default:"50"`
	ContractEnforcement            string        `envconfig:"CONTRACT_ENFORCEMENT" default:""`
	ContractDeprecationWindow      time.Duration `envconfig:"CONTRACT_DEPRECATION_WINDOW" default:"336h"`

	// Local run-cancel reconciliation (internal/job/cancel_registry.go).
	// CancelReconcileInterval is how often a node re-derives "is this run
	// cancelled?" from the run rows instead of waiting for a run_cancelled event.
	//
	// The in-process event bus does not queue — Publish drops on a full
	// subscriber buffer — and in local mode that one event is the only thing that
	// stops a cancelled run's container, so without this sweep a single lost
	// event orphans the container permanently. The sweep costs one indexed SELECT
	// per tick over the runs THIS node is executing, which is why the default is
	// seconds rather than minutes. Set it to 0 to disable the sweep and go back
	// to trusting the event alone.
	CancelReconcileInterval time.Duration `envconfig:"CANCEL_RECONCILE_INTERVAL" default:"15s"`

	// GitWriteCredentials backs the Git-PR route of apply_jobdef_patch. It is a
	// separate grant from JobdefGitSources' read-only sync credentials.
	GitWriteCredentials GitWriteCredentials `envconfig:"GIT_WRITE_CREDENTIALS"`

	// Data circuit breaker (docs/design/data-circuit-breaker.md).
	// DataAssertionsEnabled is the ONE master gate for the whole feature: off
	// means no evaluator, no metrics persistence, no routes, and the jobdef
	// `assertions`/`onViolation`/`release`/`onUpstreamHold` fields are refused at
	// validation with a message naming this variable.
	DataAssertionsEnabled bool `envconfig:"DATA_ASSERTIONS_ENABLED" default:"false"`
	// BaselineWindow is how many recent clean samples per (dataset, metric) the
	// compute-on-read baseline summarises (median + p10/p90). There is no
	// materialized baseline table; the window is a handful of small rows.
	BaselineWindow int `envconfig:"BASELINE_WINDOW" default:"20"`
	// BaselineMinSamples is the cold-start floor: below this many clean samples
	// a `deltaFromBaseline` assertion is warn-only ("seeding") — it is recorded
	// and surfaced, but never fails a task and never holds a dataset, because a
	// median over one or two runs is not a baseline. Absolute min/max bounds are
	// unaffected: they enforce from run one.
	BaselineMinSamples int `envconfig:"BASELINE_MIN_SAMPLES" default:"5"`
	// DatasetMetricRetention bounds how long DatasetMetric rows are kept. The
	// pruner is only started when DataAssertionsEnabled is set.
	DatasetMetricRetention time.Duration `envconfig:"DATASET_METRIC_RETENTION" default:"2160h"`
	// HoldParkForceStartBuffer is the safety margin subtracted alongside the
	// job's historical p95 run duration when deriving the latest safe start
	// instant (deadline - p95 - buffer) for a run parked by
	// metadata.onUpstreamHold: park.
	HoldParkForceStartBuffer time.Duration `envconfig:"HOLD_PARK_FORCE_START_BUFFER" default:"10m"`
	// HoldParkP95Samples is how many recent succeeded, non-quarantined runs of
	// a job feed the p95 duration estimate used to compute force-start times
	// for hold-parked runs.
	HoldParkP95Samples int `envconfig:"HOLD_PARK_P95_SAMPLES" default:"20"`

	// Notification Watcher
	NotificationWatcherInterval time.Duration `envconfig:"NOTIFICATION_WATCHER_INTERVAL" default:"15s"`

	// Authentication & Authorization
	AuthMode                     string        `envconfig:"AUTH_MODE" default:"none"` // none, api-key
	AuthKeyHashSecret            string        `envconfig:"AUTH_KEY_HASH_SECRET" default:""`
	AuthRequireTLS               bool          `envconfig:"AUTH_REQUIRE_TLS" default:"true"`
	TLSCert                      string        `envconfig:"TLS_CERT" default:""`
	TLSKey                       string        `envconfig:"TLS_KEY" default:""`
	TrustedProxies               string        `envconfig:"TRUSTED_PROXIES" default:""`
	AuthRateLimitPerMinute       int           `envconfig:"AUTH_RATE_LIMIT_PER_MINUTE" default:"10"`
	AuthRateLimitBurstAlert      int           `envconfig:"AUTH_RATE_LIMIT_BURST_ALERT" default:"100"`
	AuthPublicBaseURL            string        `envconfig:"AUTH_PUBLIC_BASE_URL" default:""`
	AuthSessionIdleTTL           time.Duration `envconfig:"AUTH_SESSION_IDLE_TTL" default:"8h"`
	AuthSessionAbsoluteTTL       time.Duration `envconfig:"AUTH_SESSION_ABSOLUTE_TTL" default:"24h"`
	AuthSessionCookieName        string        `envconfig:"AUTH_SESSION_COOKIE_NAME" default:"caesium_session"`
	AuthCLIKeyTTL                time.Duration `envconfig:"AUTH_CLI_KEY_TTL" default:"12h"`              // user-bound (caesium login) key lifetime; at most 7d
	AuthGroupRefreshInterval     time.Duration `envconfig:"AUTH_GROUP_REFRESH_INTERVAL" default:"15m"`   // SSO group refresh: groups older than this are refreshed in the background
	AuthGroupMaxStaleness        time.Duration `envconfig:"AUTH_GROUP_MAX_STALENESS" default:"24h"`      // past this, one synchronous refresh, else stale_groups until re-login
	AuthGroupRefreshTimeout      time.Duration `envconfig:"AUTH_GROUP_REFRESH_TIMEOUT" default:"5s"`     // bound of one group refresh
	AuthSAMLSessionAbsoluteTTL   time.Duration `envconfig:"AUTH_SAML_SESSION_ABSOLUTE_TTL" default:"8h"` // absolute lifetime of SAML sessions (SAML has no refresh grant)
	AuthRoleMapping              string        `envconfig:"AUTH_ROLE_MAPPING" default:""`
	AuthDefaultRole              string        `envconfig:"AUTH_DEFAULT_ROLE" default:""`
	AuthPolicyFile               string        `envconfig:"AUTH_POLICY_FILE" default:""`               // access policy file; unset keeps the role-mapping translation
	AuthPolicyReloadInterval     time.Duration `envconfig:"AUTH_POLICY_RELOAD_INTERVAL" default:"10s"` // policy file poll; ignored without a file
	AuthOIDCEnabled              bool          `envconfig:"AUTH_OIDC_ENABLED" default:"false"`
	AuthOIDCIssuerURL            string        `envconfig:"AUTH_OIDC_ISSUER_URL" default:""`
	AuthOIDCClientID             string        `envconfig:"AUTH_OIDC_CLIENT_ID" default:""`
	AuthOIDCClientSecret         string        `envconfig:"AUTH_OIDC_CLIENT_SECRET" default:""`
	AuthOIDCScopes               string        `envconfig:"AUTH_OIDC_SCOPES" default:"openid profile email groups"`
	AuthOIDCGroupsClaim          string        `envconfig:"AUTH_OIDC_GROUPS_CLAIM" default:"groups"`
	AuthOIDCRedirectURL          string        `envconfig:"AUTH_OIDC_REDIRECT_URL" default:""`
	AuthSAMLEnabled              bool          `envconfig:"AUTH_SAML_ENABLED" default:"false"`
	AuthSAMLIDPMetadataURL       string        `envconfig:"AUTH_SAML_IDP_METADATA_URL" default:""`
	AuthSAMLIDPMetadataXML       string        `envconfig:"AUTH_SAML_IDP_METADATA_XML" default:""`
	AuthSAMLIDPMetadataFile      string        `envconfig:"AUTH_SAML_IDP_METADATA_FILE" default:""`
	AuthSAMLSPEntityID           string        `envconfig:"AUTH_SAML_SP_ENTITY_ID" default:""`
	AuthSAMLSPCert               string        `envconfig:"AUTH_SAML_SP_CERT" default:""`
	AuthSAMLSPKey                string        `envconfig:"AUTH_SAML_SP_KEY" default:""`
	AuthSAMLACSURL               string        `envconfig:"AUTH_SAML_ACS_URL" default:""`
	AuthSAMLMetadataURL          string        `envconfig:"AUTH_SAML_METADATA_URL" default:""`
	AuthSAMLGroupsAttribute      string        `envconfig:"AUTH_SAML_GROUPS_ATTRIBUTE" default:"groups"`
	AuthLDAPEnabled              bool          `envconfig:"AUTH_LDAP_ENABLED" default:"false"`
	AuthLDAPURL                  string        `envconfig:"AUTH_LDAP_URL" default:""`
	AuthLDAPStartTLS             bool          `envconfig:"AUTH_LDAP_START_TLS" default:"false"`
	AuthLDAPCAFile               string        `envconfig:"AUTH_LDAP_CA_FILE" default:""` // PEM CA bundle that verifies the directory; empty = system roots
	AuthLDAPBindDN               string        `envconfig:"AUTH_LDAP_BIND_DN" default:""`
	AuthLDAPBindPassword         string        `envconfig:"AUTH_LDAP_BIND_PASSWORD" default:""`
	AuthLDAPUserBaseDN           string        `envconfig:"AUTH_LDAP_USER_BASE_DN" default:""`
	AuthLDAPUserFilter           string        `envconfig:"AUTH_LDAP_USER_FILTER" default:"(uid={username})"`
	AuthLDAPGroupBaseDN          string        `envconfig:"AUTH_LDAP_GROUP_BASE_DN" default:""`
	AuthLDAPGroupFilter          string        `envconfig:"AUTH_LDAP_GROUP_FILTER" default:""`
	AuthLDAPGroupAttribute       string        `envconfig:"AUTH_LDAP_GROUP_ATTRIBUTE" default:"cn"`
	AuthLDAPUsernameAttribute    string        `envconfig:"AUTH_LDAP_USERNAME_ATTRIBUTE" default:"uid"`
	AuthLDAPEmailAttribute       string        `envconfig:"AUTH_LDAP_EMAIL_ATTRIBUTE" default:"mail"`
	AuthLDAPDisplayNameAttribute string        `envconfig:"AUTH_LDAP_DISPLAY_NAME_ATTRIBUTE" default:"displayName"`
	AuthLDAPTimeout              time.Duration `envconfig:"AUTH_LDAP_TIMEOUT" default:"10s"`

	// Run-owner coordination (Phase 2).
	// CAESIUM_RUN_OWNER_ENABLED enables the run-owner coordination mode.
	// Default false — the system behaves byte-identically to Phase 1 when off.
	RunOwnerEnabled bool `envconfig:"RUN_OWNER_ENABLED" default:"false"`
	// CAESIUM_RUN_LEASE_TTL is how long an owner holds a run lease before
	// another node may take over.  Default 30s; must be > 0 when owner mode
	// is enabled.
	RunLeaseTTL time.Duration `envconfig:"RUN_LEASE_TTL" default:"30s"`

	// CAESIUM_RUN_OWNER_DISPATCH_INTERVAL is the polling cadence for the
	// per-node owner dispatch loop.  Smaller values reduce task-start latency
	// at the cost of more DB reads per second.  Default 1s.
	RunOwnerDispatchInterval time.Duration `envconfig:"RUN_OWNER_DISPATCH_INTERVAL" default:"1s"`
	// CAESIUM_RUN_OWNER_DISPATCH_BATCH caps the number of tasks dispatched per
	// tick per owned run.  Prevents a large fan-out from stalling the loop.
	// Default 64.
	RunOwnerDispatchBatch int `envconfig:"RUN_OWNER_DISPATCH_BATCH" default:"64"`
	// CAESIUM_RUN_OWNER_DISPATCH_DEADLINE is the task execution deadline added
	// to time.Now() in each DispatchRequest.  Workers use this to bound how long
	// they hold the claim before returning it.  Default 5m.
	RunOwnerDispatchDeadline time.Duration `envconfig:"RUN_OWNER_DISPATCH_DEADLINE" default:"5m"`
	// CAESIUM_RUN_OWNER_DISPATCH_PROGRESS_DEADLINE is how long a ready task may
	// keep being refused by workers for lack of execution capacity before the
	// dispatch loop surfaces it as a stall (warn log +
	// caesium_dispatch_stalled_total).  It does not cancel or fail the task —
	// dispatch keeps retrying on an exponential backoff — it only makes a run
	// that cannot start visible instead of silent.  Default 10m.
	RunOwnerDispatchProgressDeadline time.Duration `envconfig:"RUN_OWNER_DISPATCH_PROGRESS_DEADLINE" default:"10m"`

	// CAESIUM_INTERNAL_PORT is the port for the dedicated internal mTLS listener
	// that hosts the run-owner endpoints (/internal/dispatch, /internal/complete).
	// It is separate from the public API port so the public server can remain
	// plain HTTP while node-to-node coordination traffic is mutually
	// authenticated.  Only bound when owner mode is enabled.  Default 8443.
	InternalPort int `envconfig:"INTERNAL_PORT" default:"8443"`
	// CAESIUM_INTERNAL_MTLS_CA/CERT/KEY are PEM file paths configuring mutual TLS
	// on the internal listener.  CA validates peer (client) certificates;
	// CERT/KEY are this node's own identity — presented both as the listener's
	// server certificate and as the client certificate when this node POSTs to a
	// peer's internal endpoints.  All three are required when owner mode is
	// enabled (enforced at startup).
	InternalMTLSCA   string `envconfig:"INTERNAL_MTLS_CA" default:""`
	InternalMTLSCert string `envconfig:"INTERNAL_MTLS_CERT" default:""`
	InternalMTLSKey  string `envconfig:"INTERNAL_MTLS_KEY" default:""`
	// CAESIUM_INTERNAL_MTLS_TOKEN optionally separates the auto-provisioning
	// PKI token from CAESIUM_INTERNAL_WAKEUP_TOKEN. When empty, the wakeup token
	// is used for HKDF key derivation.
	InternalMTLSToken string `envconfig:"INTERNAL_MTLS_TOKEN" default:""`
	// Auto-provisioned internal mTLS rotation settings. These apply only when
	// owner mode is on and explicit mTLS files are not provided.
	InternalMTLSCATTL             time.Duration `envconfig:"INTERNAL_MTLS_CA_TTL" default:"43800h"`
	InternalMTLSLeafTTL           time.Duration `envconfig:"INTERNAL_MTLS_LEAF_TTL" default:"720h"`
	InternalMTLSLeafRenewBefore   time.Duration `envconfig:"INTERNAL_MTLS_LEAF_RENEW_BEFORE" default:"240h"`
	InternalMTLSCARenewBefore     time.Duration `envconfig:"INTERNAL_MTLS_CA_RENEW_BEFORE" default:"720h"`
	InternalMTLSEnrollmentTimeout time.Duration `envconfig:"INTERNAL_MTLS_ENROLLMENT_TIMEOUT" default:"2m"`

	// Run-owner checkpointing (Phase 2 B3).  The owner persists an in-memory
	// state checkpoint whichever comes first of RUN_CHECKPOINT_EVENTS terminal
	// transitions or RUN_CHECKPOINT_INTERVAL elapsed.  RUN_CHECKPOINT_FULL_EVERY
	// is the number of checkpoints between full snapshots (intervening ones are
	// deltas); v1 writes full snapshots only, so it is currently advisory.
	RunCheckpointEvents    int           `envconfig:"RUN_CHECKPOINT_EVENTS" default:"100"`
	RunCheckpointInterval  time.Duration `envconfig:"RUN_CHECKPOINT_INTERVAL" default:"2s"`
	RunCheckpointFullEvery int           `envconfig:"RUN_CHECKPOINT_FULL_EVERY" default:"10"`

	// CAESIUM_RUN_OWNER_IN_MEMORY gates the B3 in-memory advancement path: the
	// owner advances the DAG in memory (run.RunState), writes only terminal
	// task_runs rows (no per-transition predecessor UPDATEs), and checkpoints for
	// fast failover.  Default false — when off, completions take the proven
	// SQL-advancement path (B2), byte-identical.  Requires RUN_OWNER_ENABLED.
	RunOwnerInMemory bool `envconfig:"RUN_OWNER_IN_MEMORY" default:"false"`

	// Agent-in-the-loop remediation (Phase 0). The whole feature is gated behind
	// CAESIUM_AGENT_REMEDIATION_ENABLED — a deployment that never enables it pays
	// nothing (the leader-gated incident subscriber and timer sweeper are not
	// started). Default false.
	AgentRemediationEnabled bool `envconfig:"AGENT_REMEDIATION_ENABLED" default:"false"`
	// CAESIUM_AGENT_INCIDENT_COOLDOWN suppresses re-opening an incident for the
	// same (job, task, class) key within this window after the previous one
	// closed, damping flapping. Default 15m.
	AgentIncidentCooldown time.Duration `envconfig:"AGENT_INCIDENT_COOLDOWN" default:"15m"`
	// CAESIUM_AGENT_MAX_CONCURRENT_SESSIONS caps globally-active agent sessions,
	// enforced by the leader-gated session dispatcher (not per-process, which an
	// N-node cluster would multiply). Default 1.
	AgentMaxConcurrentSessions int `envconfig:"AGENT_MAX_CONCURRENT_SESSIONS" default:"1"`
	// CAESIUM_AGENT_SESSION_TIMEOUT is the wall-clock budget a single agent
	// session may run before it is forcibly stopped and marked timed_out.
	AgentSessionTimeout time.Duration `envconfig:"AGENT_SESSION_TIMEOUT" default:"10m"`
	// CAESIUM_AGENT_DEFAULT_PROFILE optionally names a bootstrap AgentProfile the
	// session supervisor launches and whose playbook the triage bundle surfaces.
	AgentDefaultProfile string `envconfig:"AGENT_DEFAULT_PROFILE" default:""`
	// CAESIUM_AGENT_APPROVAL_REDRIVE_INTERVAL is how often the leader sweeps for
	// approved tier-3 actions that were never dispatched (a process death between
	// the decision commit and the execute). Default 30s.
	AgentApprovalRedriveInterval time.Duration `envconfig:"AGENT_APPROVAL_REDRIVE_INTERVAL" default:"30s"`
	// CAESIUM_AGENT_APPROVAL_REDRIVE_GRACE is how long an approved action must
	// have sat before the sweep picks it up. It exists so the sweep does not race
	// the synchronous dispatch that normally follows a decision; it must
	// comfortably exceed one dispatch. Default 2m.
	AgentApprovalRedriveGrace time.Duration `envconfig:"AGENT_APPROVAL_REDRIVE_GRACE" default:"2m"`
	// CAESIUM_AGENT_HOLD_RECONCILE_INTERVAL is how often the leader converges
	// data_quality_hold incidents on hold state, for a dataset_held or
	// dataset_released this node never handled. A hold must also have been open
	// this long before the sweep opens its incident, so the sweep does not race
	// the event. Default 30s.
	AgentHoldReconcileInterval time.Duration `envconfig:"AGENT_HOLD_RECONCILE_INTERVAL" default:"30s"`

	// Execution connectors are off unless CAESIUM_CONNECTORS_ENABLED=true.
	// An unset or false gate ignores CAESIUM_CONNECTORS_CONFIG_FILE.
	// CAESIUM_CONNECTORS_CONFIG_PREVIOUS_FINGERPRINT names the stored fingerprint
	// a later epoch transition must replace. It is not part of the contract
	// fingerprint and is not enforced until that transition exists.
	ConnectorsEnabled                   bool   `envconfig:"CONNECTORS_ENABLED" default:"false"`
	ConnectorsConfigFile                string `envconfig:"CONNECTORS_CONFIG_FILE" default:""`
	ConnectorsConfigPreviousFingerprint string `envconfig:"CONNECTORS_CONFIG_PREVIOUS_FINGERPRINT" default:""`
}

// SSOEnabled reports whether any SSO provider is configured.
func (e Environment) SSOEnabled() bool {
	return e.AuthOIDCEnabled || e.AuthSAMLEnabled || e.AuthLDAPEnabled
}

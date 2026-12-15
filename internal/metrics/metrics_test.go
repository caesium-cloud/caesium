package metrics

import (
	"testing"

	metrictestutil "github.com/caesium-cloud/caesium/internal/metrics/testutil"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/suite"
)

type MetricsSuite struct {
	suite.Suite
	registry *prometheus.Registry
}

func TestMetricsSuite(t *testing.T) {
	suite.Run(t, new(MetricsSuite))
}

func (s *MetricsSuite) SetupTest() {
	s.registry = prometheus.NewRegistry()
	s.registry.MustRegister(
		JobRunsTotal,
		JobRunDurationSeconds,
		TaskRunsTotal,
		TaskRunDurationSeconds,
		TaskRegisterBatchSize,
		JobsActive,
		CallbackRunsTotal,
		TriggerFiresTotal,
		WorkerClaimsTotal,
		WorkerClaimContentionTotal,
		DBBusyRetriesTotal,
		ReclaimDurationSeconds,
		WorkerLeaseExpirationsTotal,
		TaskRetriesTotal,
		WebhookAuthFailuresTotal,
		EventBusDroppedTotal,
		TriggerChainDepth,
		TriggerChainRejectedTotal,
		EventTriggerMatchesTotal,
		EventsIngestedTotal,
		EventBridgeFailuresTotal,
		ContractFindingsTotal,
		SSOLoginsTotal,
		SSOLoginDurationSeconds,
		SSOLogoutsTotal,
		ContractBreaksBlockedTotal,
	)
}

func (s *MetricsSuite) TestJobRunsTotalIncrements() {
	JobRunsTotal.WithLabelValues("job-1", "succeeded").Inc()
	JobRunsTotal.WithLabelValues("job-1", "failed").Inc()
	JobRunsTotal.WithLabelValues("job-1", "failed").Inc()

	val := metrictestutil.CounterValue(s.T(), JobRunsTotal, "job-1", "succeeded")
	s.GreaterOrEqual(val, float64(1))

	val = metrictestutil.CounterValue(s.T(), JobRunsTotal, "job-1", "failed")
	s.GreaterOrEqual(val, float64(2))
}

func (s *MetricsSuite) TestJobRunDurationObserves() {
	JobRunDurationSeconds.WithLabelValues("job-1", "succeeded").Observe(42.5)

	families, err := s.registry.Gather()
	s.Require().NoError(err)

	found := false
	for _, fam := range families {
		if fam.GetName() == "caesium_job_run_duration_seconds" {
			for _, m := range fam.GetMetric() {
				h := m.GetHistogram()
				if h != nil && h.GetSampleCount() > 0 {
					found = true
					s.Equal(uint64(1), h.GetSampleCount())
					s.Equal(42.5, h.GetSampleSum())
				}
			}
		}
	}
	s.True(found, "expected histogram sample")
}

func (s *MetricsSuite) TestFanOutMetricsRegistered() {
	s.registry.MustRegister(FanOutPartitionsTotal, FanOutGroupDurationSeconds)
	FanOutPartitionsTotal.WithLabelValues("ingest", "process-file").Add(4)
	FanOutGroupDurationSeconds.WithLabelValues("ingest", "process-file").Observe(12.5)

	families, err := s.registry.Gather()
	s.Require().NoError(err)

	names := map[string]bool{}
	for _, fam := range families {
		names[fam.GetName()] = true
	}
	s.True(names["caesium_fanout_partitions_total"], "fan-out partition counter must be gatherable")
	s.True(names["caesium_fanout_group_duration_seconds"], "fan-out group duration histogram must be gatherable")
}

func (s *MetricsSuite) TestTaskRunsTotalIncrements() {
	TaskRunsTotal.WithLabelValues("job-1", "task-1", "docker", "succeeded").Inc()

	val := metrictestutil.CounterValue(s.T(), TaskRunsTotal, "job-1", "task-1", "docker", "succeeded")
	s.GreaterOrEqual(val, float64(1))
}

func (s *MetricsSuite) TestTaskRunDurationObserves() {
	TaskRunDurationSeconds.WithLabelValues("job-1", "docker", "failed").Observe(10.0)

	families, err := s.registry.Gather()
	s.Require().NoError(err)

	found := false
	for _, fam := range families {
		if fam.GetName() == "caesium_task_run_duration_seconds" {
			for _, m := range fam.GetMetric() {
				h := m.GetHistogram()
				if h != nil && h.GetSampleCount() > 0 {
					found = true
				}
			}
		}
	}
	s.True(found, "expected task histogram sample")
}

func (s *MetricsSuite) TestTaskRegisterBatchSizeObserves() {
	var before dto.Metric
	s.Require().NoError(TaskRegisterBatchSize.Write(&before))

	TaskRegisterBatchSize.Observe(12)

	var after dto.Metric
	s.Require().NoError(TaskRegisterBatchSize.Write(&after))
	s.Equal(before.GetHistogram().GetSampleCount()+1, after.GetHistogram().GetSampleCount())
	s.InDelta(before.GetHistogram().GetSampleSum()+12, after.GetHistogram().GetSampleSum(), 0.000001)
}

func (s *MetricsSuite) TestTriggerChainMetricsObserveAndIncrement() {
	beforeDrop := metrictestutil.CounterValue(s.T(), EventBusDroppedTotal, "run_completed")
	EventBusDroppedTotal.WithLabelValues("run_completed").Inc()
	s.GreaterOrEqual(metrictestutil.CounterValue(s.T(), EventBusDroppedTotal, "run_completed"), beforeDrop+1)

	var beforeDepth dto.Metric
	s.Require().NoError(TriggerChainDepth.Write(&beforeDepth))
	TriggerChainDepth.Observe(3)
	var afterDepth dto.Metric
	s.Require().NoError(TriggerChainDepth.Write(&afterDepth))
	s.Equal(beforeDepth.GetHistogram().GetSampleCount()+1, afterDepth.GetHistogram().GetSampleCount())

	var beforeRejected dto.Metric
	s.Require().NoError(TriggerChainRejectedTotal.Write(&beforeRejected))
	TriggerChainRejectedTotal.Inc()
	var afterRejected dto.Metric
	s.Require().NoError(TriggerChainRejectedTotal.Write(&afterRejected))
	s.GreaterOrEqual(afterRejected.GetCounter().GetValue(), beforeRejected.GetCounter().GetValue()+1)
}

func (s *MetricsSuite) TestJobsActiveGauge() {
	JobsActive.WithLabelValues("job-1").Inc()
	JobsActive.WithLabelValues("job-1").Inc()
	JobsActive.WithLabelValues("job-1").Dec()

	val := s.gaugeValue(JobsActive, "job-1")
	s.GreaterOrEqual(val, float64(1))
}

func (s *MetricsSuite) TestCallbackRunsTotalIncrements() {
	CallbackRunsTotal.WithLabelValues("job-1", "succeeded").Inc()

	val := metrictestutil.CounterValue(s.T(), CallbackRunsTotal, "job-1", "succeeded")
	s.GreaterOrEqual(val, float64(1))
}

func (s *MetricsSuite) TestTriggerFiresTotalIncrements() {
	TriggerFiresTotal.WithLabelValues("job-1", "cron").Inc()

	val := metrictestutil.CounterValue(s.T(), TriggerFiresTotal, "job-1", "cron")
	s.GreaterOrEqual(val, float64(1))
}

func (s *MetricsSuite) TestWorkerClaimsTotalIncrements() {
	WorkerClaimsTotal.WithLabelValues("node-a").Inc()

	val := metrictestutil.CounterValue(s.T(), WorkerClaimsTotal, "node-a")
	s.GreaterOrEqual(val, float64(1))
}

func (s *MetricsSuite) TestWorkerClaimContentionTotalIncrements() {
	WorkerClaimContentionTotal.WithLabelValues("node-a").Inc()
	WorkerClaimContentionTotal.WithLabelValues("node-a").Inc()

	val := metrictestutil.CounterValue(s.T(), WorkerClaimContentionTotal, "node-a")
	s.GreaterOrEqual(val, float64(2))
}

func (s *MetricsSuite) TestDBBusyRetriesTotalIncrements() {
	DBBusyRetriesTotal.Inc()
	DBBusyRetriesTotal.Inc()

	var m dto.Metric
	s.Require().NoError(DBBusyRetriesTotal.Write(&m))
	s.GreaterOrEqual(m.GetCounter().GetValue(), float64(2))
}

func (s *MetricsSuite) TestReclaimDurationSecondsObserves() {
	ReclaimDurationSeconds.Observe(0.125)

	families, err := s.registry.Gather()
	s.Require().NoError(err)

	found := false
	for _, fam := range families {
		if fam.GetName() == "caesium_reclaim_duration_seconds" {
			for _, m := range fam.GetMetric() {
				h := m.GetHistogram()
				if h != nil && h.GetSampleCount() > 0 {
					found = true
				}
			}
		}
	}
	s.True(found, "expected reclaim duration histogram sample")
}

func (s *MetricsSuite) TestWorkerLeaseExpirationsTotalAdds() {
	WorkerLeaseExpirationsTotal.WithLabelValues("node-a").Add(3)

	val := metrictestutil.CounterValue(s.T(), WorkerLeaseExpirationsTotal, "node-a")
	s.GreaterOrEqual(val, float64(3))
}

func (s *MetricsSuite) TestWebhookAuthFailuresTotalIncrements() {
	WebhookAuthFailuresTotal.WithLabelValues("github/push", "invalid_signature").Inc()
	WebhookAuthFailuresTotal.WithLabelValues("github/push", "replayed_request").Inc()
	WebhookAuthFailuresTotal.WithLabelValues("github/push", "replayed_request").Inc()

	val := metrictestutil.CounterValue(s.T(), WebhookAuthFailuresTotal, "github/push", "invalid_signature")
	s.GreaterOrEqual(val, float64(1))

	val = metrictestutil.CounterValue(s.T(), WebhookAuthFailuresTotal, "github/push", "replayed_request")
	s.GreaterOrEqual(val, float64(2))
}

func (s *MetricsSuite) TestEventsIngestedTotalIncrements() {
	EventsIngestedTotal.WithLabelValues("ingest").Inc()
	EventsIngestedTotal.WithLabelValues("ingest").Inc()

	val := metrictestutil.CounterValue(s.T(), EventsIngestedTotal, "ingest")
	s.GreaterOrEqual(val, float64(2))
}

func (s *MetricsSuite) TestEventTriggerMatchesTotalIncrements() {
	EventTriggerMatchesTotal.WithLabelValues("trigger-1").Inc()
	EventTriggerMatchesTotal.WithLabelValues("trigger-1").Inc()

	val := metrictestutil.CounterValue(s.T(), EventTriggerMatchesTotal, "trigger-1")
	s.GreaterOrEqual(val, float64(2))
}

func (s *MetricsSuite) TestEventBridgeFailuresTotalIncrements() {
	EventBridgeFailuresTotal.WithLabelValues("webhook").Inc()

	val := metrictestutil.CounterValue(s.T(), EventBridgeFailuresTotal, "webhook")
	s.GreaterOrEqual(val, float64(1))
}

func (s *MetricsSuite) TestContractFindingsTotalIncrements() {
	ContractFindingsTotal.WithLabelValues("breaking").Inc()
	ContractFindingsTotal.WithLabelValues("unknown").Inc()
	ContractFindingsTotal.WithLabelValues("unknown").Inc()

	val := metrictestutil.CounterValue(s.T(), ContractFindingsTotal, "breaking")
	s.GreaterOrEqual(val, float64(1))

	val = metrictestutil.CounterValue(s.T(), ContractFindingsTotal, "unknown")
	s.GreaterOrEqual(val, float64(2))
}

func (s *MetricsSuite) TestSSOLoginsTotalIncrements() {
	SSOLoginsTotal.WithLabelValues("oidc", "success").Inc()
	SSOLoginsTotal.WithLabelValues("oidc", "denied").Inc()
	SSOLoginsTotal.WithLabelValues("oidc", "denied").Inc()

	val := metrictestutil.CounterValue(s.T(), SSOLoginsTotal, "oidc", "success")
	s.GreaterOrEqual(val, float64(1))

	val = metrictestutil.CounterValue(s.T(), SSOLoginsTotal, "oidc", "denied")
	s.GreaterOrEqual(val, float64(2))
}

func (s *MetricsSuite) TestSSOLoginDurationObserves() {
	SSOLoginDurationSeconds.WithLabelValues("saml").Observe(0.25)

	families, err := s.registry.Gather()
	s.Require().NoError(err)

	found := false
	for _, fam := range families {
		if fam.GetName() == "caesium_sso_login_duration_seconds" {
			for _, m := range fam.GetMetric() {
				h := m.GetHistogram()
				if h != nil && h.GetSampleCount() > 0 {
					found = true
				}
			}
		}
	}
	s.True(found, "expected SSO login duration histogram sample")
}

func (s *MetricsSuite) TestSSOLogoutsTotalIncrements() {
	SSOLogoutsTotal.WithLabelValues("success").Inc()
	SSOLogoutsTotal.WithLabelValues("error").Inc()
	SSOLogoutsTotal.WithLabelValues("error").Inc()

	val := metrictestutil.CounterValue(s.T(), SSOLogoutsTotal, "success")
	s.GreaterOrEqual(val, float64(1))

	val = metrictestutil.CounterValue(s.T(), SSOLogoutsTotal, "error")
	s.GreaterOrEqual(val, float64(2))
}

func (s *MetricsSuite) TestContractBreaksBlockedTotalIncrements() {
	ContractBreaksBlockedTotal.WithLabelValues("producer.output.customer_id").Inc()

	val := metrictestutil.CounterValue(s.T(), ContractBreaksBlockedTotal, "producer.output.customer_id")
	s.GreaterOrEqual(val, float64(1))
}

func (s *MetricsSuite) gaugeValue(vec *prometheus.GaugeVec, labels ...string) float64 {
	gauge, err := vec.GetMetricWithLabelValues(labels...)
	s.Require().NoError(err)
	return metrictestutil.GaugeValue(s.T(), gauge)
}

// TestAuthGroupRefreshTotalRegistered: the group refresh counter
// (identity-and-access E2) is registered by Register and counts per
// provider and outcome.
func (s *MetricsSuite) TestAuthGroupRefreshTotalRegistered() {
	Register()
	before := metrictestutil.CounterValue(s.T(), AuthGroupRefreshTotal, "ldap", "success")
	AuthGroupRefreshTotal.WithLabelValues("ldap", "success").Inc()
	s.Equal(before+1, metrictestutil.CounterValue(s.T(), AuthGroupRefreshTotal, "ldap", "success"))
	families, err := prometheus.DefaultGatherer.Gather()
	s.Require().NoError(err)
	found := false
	for _, family := range families {
		if family.GetName() == "caesium_auth_group_refresh_total" {
			found = true
		}
	}
	s.True(found, "caesium_auth_group_refresh_total is not registered")
}

func (s *MetricsSuite) TestResourceFamiliesRegisteredAndObserved() {
	Register()
	TaskOOMKillsTotal.WithLabelValues("stats-job", "stats-task", "docker").Inc()
	TaskCPUSecondsTotal.WithLabelValues("stats-job", "stats-task", "docker").Add(1.25)
	TaskMemoryPeakBytes.WithLabelValues("stats-job", "stats-task", "docker").Observe(4096)
	s.Equal(1.0, metrictestutil.CounterValue(s.T(), TaskOOMKillsTotal, "stats-job", "stats-task", "docker"))
	s.Equal(1.25, metrictestutil.CounterValue(s.T(), TaskCPUSecondsTotal, "stats-job", "stats-task", "docker"))
	s.Equal(uint64(1), metrictestutil.HistogramSampleCount(s.T(), TaskMemoryPeakBytes, "stats-job", "stats-task", "docker"))
	families, err := prometheus.DefaultGatherer.Gather()
	s.Require().NoError(err)
	found := map[string]bool{}
	for _, family := range families {
		found[family.GetName()] = true
	}
	for _, name := range []string{"caesium_task_oom_kills_total", "caesium_task_cpu_seconds_total", "caesium_task_memory_peak_bytes"} {
		s.True(found[name], "missing registered family %s", name)
	}
}

func (s *MetricsSuite) TestDeleteJobMetricsRemovesOnlyTargetJob() {
	JobRunsTotal.WithLabelValues("job-del", "succeeded").Inc()
	JobRunsTotal.WithLabelValues("job-keep", "succeeded").Inc()
	JobsActive.WithLabelValues("job-del").Set(1)
	JobsActive.WithLabelValues("job-keep").Set(1)

	DeleteJobMetrics("job-del")

	s.Equal(0.0, metrictestutil.CounterValue(s.T(), JobRunsTotal, "job-del", "succeeded"))
	s.GreaterOrEqual(metrictestutil.CounterValue(s.T(), JobRunsTotal, "job-keep", "succeeded"), 1.0)
	s.Equal(0.0, s.gaugeValue(JobsActive, "job-del"))
	s.Equal(1.0, s.gaugeValue(JobsActive, "job-keep"))
}

func (s *MetricsSuite) TestRuntimeAndDBTelemetryRegistered() {
	Register()
	DBPoolStatementsTotal.WithLabelValues("read", "select").Inc()
	DBQueryDurationSeconds.WithLabelValues("read", "select").Observe(0.001)
	OwnerCompleteDurationSeconds.Observe(0.002)
	OwnerDispatchTickDurationSeconds.Observe(0.003)
	OwnerCheckpointDurationSeconds.Observe(0.004)
	OwnerCheckpointBytes.Observe(1024)
	OwnerRecoveryDurationSeconds.Observe(0.01)
	EventBusSubscribers.Set(2)
	DqliteRPCDurationSeconds.WithLabelValues("cluster").Observe(0.001)

	families, err := prometheus.DefaultGatherer.Gather()
	s.Require().NoError(err)
	found := map[string]bool{}
	for _, family := range families {
		found[family.GetName()] = true
	}
	for _, name := range []string{
		"caesium_db_pool_statements_total",
		"caesium_db_query_duration_seconds",
		"caesium_owner_complete_duration_seconds",
		"caesium_owner_dispatch_tick_duration_seconds",
		"caesium_owner_checkpoint_duration_seconds",
		"caesium_owner_checkpoint_bytes",
		"caesium_owner_recovery_duration_seconds",
		"caesium_event_bus_subscribers",
		"caesium_dqlite_rpc_duration_seconds",
		"go_sched_latencies_seconds",
		"go_sync_mutex_wait_total_seconds_total",
	} {
		s.True(found[name], "missing registered family %s", name)
	}
}

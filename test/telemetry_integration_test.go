//go:build integration

package test

import (
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
)

// TestTelemetryMetricsSurface verifies the live /metrics endpoint exposes the
// DB pool, runtime scheduler/mutex, and sub-5ms HTTP histogram metrics, serves
// gzip when requested, skips /metrics itself, and collapses unknown 404 paths
// and arbitrary Host headers.
func (s *IntegrationTestSuite) TestTelemetryMetricsSurface() {
	client := &http.Client{Timeout: 5 * time.Second}

	probeA := uuid.NewString()
	probeB := uuid.NewString()
	hostA := "probe-" + probeA + ".example"
	for _, tc := range []struct {
		path string
		host string
	}{
		{"/v1/nonexistent-telemetry-" + probeA, hostA},
		{"/v1/nonexistent-telemetry-" + probeB, "probe-" + probeB + ".example"},
	} {
		req, err := http.NewRequestWithContext(s.T().Context(), http.MethodGet, s.caesiumURL+tc.path, nil)
		s.Require().NoError(err)
		req.Host = tc.host
		s.authorize(req)
		resp, err := client.Do(req)
		s.Require().NoError(err)
		_, _ = io.Copy(io.Discard, resp.Body)
		s.Require().NoError(resp.Body.Close())
	}

	// Trigger at least one DB-backed read so pool statement counters are populated.
	jobsResp, err := s.doRequest(http.MethodGet, s.caesiumURL+"/v1/jobs", nil)
	s.Require().NoError(err)
	_, _ = io.Copy(io.Discard, jobsResp.Body)
	s.Require().NoError(jobsResp.Body.Close())

	metricsReq, err := http.NewRequestWithContext(s.T().Context(), http.MethodGet, s.caesiumURL+"/metrics", nil)
	s.Require().NoError(err)
	metricsReq.Header.Set("Accept-Encoding", "gzip")
	s.authorize(metricsReq)
	metricsResp, err := client.Do(metricsReq)
	s.Require().NoError(err)
	defer metricsResp.Body.Close()
	s.Require().Equal(http.StatusOK, metricsResp.StatusCode)
	s.Require().Equal("gzip", metricsResp.Header.Get("Content-Encoding"))

	gz, err := gzip.NewReader(metricsResp.Body)
	s.Require().NoError(err)
	raw, err := io.ReadAll(gz)
	s.Require().NoError(gz.Close())
	s.Require().NoError(err)
	body := string(raw)

	for _, needle := range []string{
		"caesium_db_pool_statements_total",
		"caesium_db_query_duration_seconds_bucket",
		`caesium_request_duration_seconds_bucket{`,
		`le="0.0005"`,
		"go_sched_latencies_seconds_bucket",
		"go_sync_mutex_wait_total_seconds_total",
		"go_sql_open_connections",
		"caesium_event_bus_subscribers",
	} {
		s.Contains(body, needle, "expected %q in /metrics output", needle)
	}
	s.NotContains(body, probeA)
	s.NotContains(body, probeB)
	s.NotContains(body, hostA)
	s.NotContains(body, `url="/metrics"`)

	if pprofAddr := strings.TrimSpace(os.Getenv("CAESIUM_PPROF_ADDR")); pprofAddr != "" {
		preq, err := http.NewRequestWithContext(s.T().Context(), http.MethodGet, "http://"+pprofAddr+"/debug/pprof/", nil)
		s.Require().NoError(err)
		resp, err := client.Do(preq)
		s.Require().NoError(err)
		pbody, err := io.ReadAll(resp.Body)
		s.Require().NoError(resp.Body.Close())
		s.Require().NoError(err)
		s.Equal(http.StatusOK, resp.StatusCode)
		s.Contains(string(pbody), "heap")
	}
}

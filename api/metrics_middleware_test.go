package api

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/labstack/echo/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestMetricsMiddlewareCardinalityBucketsAndSkipper(t *testing.T) {
	oldReg, oldGather := prometheus.DefaultRegisterer, prometheus.DefaultGatherer
	reg := prometheus.NewRegistry()
	prometheus.DefaultRegisterer, prometheus.DefaultGatherer = reg, reg
	t.Cleanup(func() { prometheus.DefaultRegisterer, prometheus.DefaultGatherer = oldReg, oldGather })

	e := echo.New()
	e.Use(newMetricsMiddleware())
	e.GET("/v1/jobs/:id", func(c *echo.Context) error { return c.String(http.StatusOK, "ok") })
	e.GET("/v1/events", func(c *echo.Context) error { return c.NoContent(http.StatusOK) })
	e.POST("/v1/events", func(c *echo.Context) error { return c.NoContent(http.StatusAccepted) })
	e.GET("/v1/logs/stream", func(c *echo.Context) error { return c.NoContent(http.StatusOK) })
	e.GET("/v1/jobs/:id/runs/:run_id/logs", func(c *echo.Context) error { return c.NoContent(http.StatusOK) })
	registerMetrics(e, env.Environment{AuthMode: "none"}, nil, nil, nil, nil)

	doReq := func(method, target, host string) {
		req := httptest.NewRequestWithContext(context.Background(), method, target, nil)
		if host != "" {
			req.Host = host
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
	}

	// Distinct 404 paths and Host headers must collapse to one series.
	doReq(http.MethodGet, "/v1/does-not-exist-1", "evil-1.example")
	doReq(http.MethodGet, "/v1/does-not-exist-2", "evil-2.example")
	doReq(http.MethodGet, "/v1/jobs/abc", "host-a.example")
	doReq(http.MethodGet, "/v1/jobs/def", "host-b.example")
	// Skipped endpoints.
	doReq(http.MethodGet, "/v1/events", "host-a.example")
	doReq(http.MethodGet, "/v1/logs/stream", "host-a.example")
	doReq(http.MethodGet, "/v1/jobs/abc/runs/123/logs", "host-a.example")
	// POST /v1/events is NOT SSE and should still be recorded.
	doReq(http.MethodPost, "/v1/events", "host-a.example")

	// Scrape with gzip enabled.
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "gzip", rec.Header().Get("Content-Encoding"))

	gz, err := gzip.NewReader(rec.Body)
	require.NoError(t, err)
	raw, err := io.ReadAll(gz)
	require.NoError(t, gz.Close())
	require.NoError(t, err)
	body := string(raw)

	require.NotContains(t, body, "does-not-exist")
	require.NotContains(t, body, "evil-1.example")
	require.NotContains(t, body, "host-a.example")
	require.NotContains(t, body, `url="/v1/logs/stream"`)
	require.NotContains(t, body, `url="/metrics"`)
	require.NotContains(t, body, `method="GET",url="/v1/events"`)
	require.Contains(t, body, `method="POST",url="/v1/events"`)
	require.Contains(t, body, `caesium_request_duration_seconds_bucket{`)
	require.Contains(t, body, `le="0.0005"`)
}

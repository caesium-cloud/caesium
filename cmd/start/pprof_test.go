package start

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStartPprofServerEmptyAddrDisabled(t *testing.T) {
	srv, err := startPprofServer(context.Background(), "   ")
	require.NoError(t, err)
	require.Nil(t, srv)
	require.NoError(t, srv.Shutdown(context.Background()))
}

func TestStartPprofServerServesIsolatedMuxAndShutsDown(t *testing.T) {
	srv, err := startPprofServer(context.Background(), "127.0.0.1:0")
	require.NoError(t, err)
	require.NotNil(t, srv)

	done := make(chan error, 1)
	go func() { done <- srv.Serve() }()

	base := "http://" + srv.Addr()
	client := &http.Client{Timeout: 2 * time.Second}
	doGet := func(path string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		return resp
	}

	resp := doGet("/debug/pprof/")
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, string(body), "heap")

	resp = doGet("/debug/pprof/cmdline")
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)

	resp = doGet("/health")
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	client.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, srv.Shutdown(ctx))
	require.NoError(t, <-done)
}

package docker

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/atom"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Exercise the actual client's version negotiation and wire format. Method
// mocks cannot catch missing filters or daemon errors inside a 200 response.
func testDaemon(t *testing.T, routes *http.ServeMux) *dockerEngine {
	t.Helper()
	routes.HandleFunc("HEAD /_ping", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("API-Version", "1.45")
	})
	daemon := httptest.NewServer(routes)
	t.Cleanup(daemon.Close)
	cli, err := client.New(client.WithHost("tcp://" + daemon.Listener.Addr().String()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cli.Close()) })
	return &dockerEngine{backend: cli, ctx: t.Context()}
}

func TestDaemonListUsesLabelAndCreationTimes(t *testing.T) {
	routes := http.NewServeMux()
	routes.HandleFunc("GET /v1.45/containers/json", func(w http.ResponseWriter, r *http.Request) {
		assert.JSONEq(t, `{"label":{"cloud.caesium":true}}`, r.URL.Query().Get("filters"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"Id":"old"},{"Id":"inside"},{"Id":"new"}]`)
	})
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	routes.HandleFunc("GET /v1.45/containers/{id}/json", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		offset := map[string]time.Duration{"old": 0, "inside": time.Millisecond, "new": time.Second}[id]
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"Id":%q,"Created":%q}`, id, start.Add(offset).Format(time.RFC3339Nano))
	})
	e := testDaemon(t, routes)
	items, err := e.List(&atom.EngineListRequest{Since: start, Before: start.Add(time.Second)})
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "inside", items[0].ID())
}

func TestDaemonPullReportsStreamError(t *testing.T) {
	routes := http.NewServeMux()
	routes.HandleFunc("GET /v1.45/images/{ref}/json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"missing"}`)
	})
	routes.HandleFunc("POST /v1.45/images/create", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"status":"pulling"}`)
		fmt.Fprintln(w, `{"errorDetail":{"message":"pull denied"},"error":"pull denied"}`)
	})
	e := testDaemon(t, routes)
	_, err := e.ensureImagePresent("fixture:1")
	require.ErrorContains(t, err, "pull denied")
}

func TestDaemonStatsRequestsOneSample(t *testing.T) {
	routes := http.NewServeMux()
	routes.HandleFunc("GET /v1.45/containers/runtime/stats", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "false", r.URL.Query().Get("stream"))
		assert.Equal(t, "true", r.URL.Query().Get("one-shot"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"read":"2026-01-01T00:00:00Z","memory_stats":{"usage":4096}}`)
	})
	e := testDaemon(t, routes)
	stats, err := e.Stats(&atom.EngineStatsRequest{ID: "runtime"})
	require.NoError(t, err)
	require.NotNil(t, stats.MemoryBytes)
	assert.Equal(t, int64(4096), *stats.MemoryBytes)
}

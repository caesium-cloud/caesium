package docker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewEngineReusesSharedClientPerEnv(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:23751")
	t.Setenv("DOCKER_API_VERSION", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_TLS_VERIFY", "")

	e1, ok := NewEngine(context.Background()).(*dockerEngine)
	require.True(t, ok)
	e2, ok := NewEngine(context.Background()).(*dockerEngine)
	require.True(t, ok)
	require.Same(t, e1.backend, e2.backend, "repeated NewEngine calls with unchanged env should share the Docker client")

	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:23752")
	e3, ok := NewEngine(context.Background()).(*dockerEngine)
	require.True(t, ok)
	require.NotSame(t, e1.backend, e3.backend, "changing DOCKER_HOST must construct a distinct client")
}

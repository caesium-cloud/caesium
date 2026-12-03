package cliutil

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveContainerRuntimeEnv(t *testing.T) {
	mapEnv := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	sockSet := func(paths ...string) func(string) bool {
		set := make(map[string]struct{}, len(paths))
		for _, p := range paths {
			set[p] = struct{}{}
		}
		return func(p string) bool {
			_, ok := set[p]
			return ok
		}
	}

	t.Run("explicit DOCKER_HOST is preserved", func(t *testing.T) {
		dh, pu := resolveContainerRuntimeEnv(
			mapEnv(map[string]string{
				"DOCKER_HOST":  "tcp://127.0.0.1:2375",
				"CAESIUM_SOCK": "/custom/docker.sock",
				"HOME":         "/Users/alice",
			}),
			sockSet("/Users/alice/.docker/run/docker.sock"),
			501,
		)
		require.Empty(t, dh)
		require.Empty(t, pu)
	})

	t.Run("explicit unix DOCKER_HOST seeds CAESIUM_PODMAN_URI when CAESIUM_PODMAN=true", func(t *testing.T) {
		dh, pu := resolveContainerRuntimeEnv(
			mapEnv(map[string]string{
				"DOCKER_HOST":    "unix:///tmp/podman.sock",
				"CAESIUM_PODMAN": "true",
			}),
			sockSet(),
			1000,
		)
		require.Empty(t, dh)
		require.Equal(t, "unix:///tmp/podman.sock", pu)
	})

	t.Run("CAESIUM_SOCK resolves DOCKER_HOST when DOCKER_HOST is unset", func(t *testing.T) {
		dh, pu := resolveContainerRuntimeEnv(
			mapEnv(map[string]string{
				"CAESIUM_SOCK": "/custom/docker.sock",
				"HOME":         "/Users/alice",
			}),
			sockSet("/Users/alice/.docker/run/docker.sock"),
			501,
		)
		require.Equal(t, "unix:///custom/docker.sock", dh)
		require.Empty(t, pu)
	})

	t.Run("CAESIUM_SOCK with existing scheme is not double-prefixed", func(t *testing.T) {
		dh, pu := resolveContainerRuntimeEnv(
			mapEnv(map[string]string{
				"CAESIUM_SOCK":   "unix:///custom/podman.sock",
				"CAESIUM_PODMAN": "true",
			}),
			sockSet(),
			1000,
		)
		require.Equal(t, "unix:///custom/podman.sock", dh)
		require.Equal(t, "unix:///custom/podman.sock", pu)
	})

	t.Run("Docker Desktop run socket takes priority over desktop, colima, and orbstack", func(t *testing.T) {
		dh, pu := resolveContainerRuntimeEnv(
			mapEnv(map[string]string{"HOME": "/Users/alice"}),
			sockSet(
				"/Users/alice/.docker/run/docker.sock",
				"/Users/alice/.docker/desktop/docker.sock",
				"/Users/alice/.colima/default/docker.sock",
				"/Users/alice/.orbstack/run/docker.sock",
			),
			501,
		)
		require.Equal(t, "unix:///Users/alice/.docker/run/docker.sock", dh)
		require.Empty(t, pu)
	})

	t.Run("Docker Desktop legacy socket fallback", func(t *testing.T) {
		dh, _ := resolveContainerRuntimeEnv(
			mapEnv(map[string]string{"HOME": "/Users/alice"}),
			sockSet("/Users/alice/.docker/desktop/docker.sock"),
			501,
		)
		require.Equal(t, "unix:///Users/alice/.docker/desktop/docker.sock", dh)
	})

	t.Run("Colima and OrbStack socket fallbacks", func(t *testing.T) {
		dh, _ := resolveContainerRuntimeEnv(
			mapEnv(map[string]string{"HOME": "/Users/alice"}),
			sockSet("/Users/alice/.colima/default/docker.sock"),
			501,
		)
		require.Equal(t, "unix:///Users/alice/.colima/default/docker.sock", dh)

		dh, _ = resolveContainerRuntimeEnv(
			mapEnv(map[string]string{"HOME": "/Users/alice"}),
			sockSet("/Users/alice/.orbstack/run/docker.sock"),
			501,
		)
		require.Equal(t, "unix:///Users/alice/.orbstack/run/docker.sock", dh)
	})

	t.Run("Podman mode prefers XDG_RUNTIME_DIR then /run/user/<uid>", func(t *testing.T) {
		dh, pu := resolveContainerRuntimeEnv(
			mapEnv(map[string]string{
				"CAESIUM_PODMAN":  "true",
				"XDG_RUNTIME_DIR": "/run/user/1000",
			}),
			sockSet("/run/user/1000/podman/podman.sock"),
			1000,
		)
		require.Equal(t, "unix:///run/user/1000/podman/podman.sock", dh)
		require.Equal(t, "unix:///run/user/1000/podman/podman.sock", pu)

		dh, pu = resolveContainerRuntimeEnv(
			mapEnv(map[string]string{
				"CAESIUM_PODMAN":     "true",
				"CAESIUM_PODMAN_URI": "unix:///already/set.sock",
			}),
			sockSet("/run/user/1000/podman/podman.sock"),
			1000,
		)
		require.Equal(t, "unix:///run/user/1000/podman/podman.sock", dh)
		require.Empty(t, pu)
	})

	t.Run("no home sockets leaves DOCKER_HOST unset for default /var/run/docker.sock", func(t *testing.T) {
		dh, pu := resolveContainerRuntimeEnv(
			mapEnv(map[string]string{"HOME": "/Users/alice"}),
			sockSet("/var/run/docker.sock"),
			501,
		)
		require.Empty(t, dh)
		require.Empty(t, pu)
	})
}

func TestConfigureContainerRuntimeEnvWithRealUnixSocket(t *testing.T) {
	// macOS Unix socket paths have a 104-byte sun_path limit; keep the temp dir short.
	home, err := os.MkdirTemp("", "csock")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(home) })

	sockDir := filepath.Join(home, ".docker", "run")
	require.NoError(t, os.MkdirAll(sockDir, 0o755))
	sockPath := filepath.Join(sockDir, "docker.sock")

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sockPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	t.Setenv("DOCKER_HOST", "")
	t.Setenv("CAESIUM_SOCK", "")
	t.Setenv("CAESIUM_PODMAN", "")
	t.Setenv("CAESIUM_PODMAN_URI", "")
	t.Setenv("HOME", home)

	ConfigureContainerRuntimeEnv()
	require.Equal(t, "unix://"+sockPath, os.Getenv("DOCKER_HOST"))
}

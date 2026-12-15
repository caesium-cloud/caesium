package dbbackup

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPrivateSocketOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "export.sock")
	ctx := t.Context()
	require.NoError(t, os.WriteFile(path, []byte("keep"), 0600))
	_, err := bind(ctx, path)
	require.Error(t, err)
	require.FileExists(t, path)
	require.NoError(t, os.Remove(path))
	stale, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	require.NoError(t, err)
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	require.NoError(t, stale.Close())
	ln, err := bind(ctx, path)
	require.NoError(t, err)
	defer ln.Close()
	fi, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), fi.Mode().Perm())
	_, err = bind(ctx, path)
	require.Error(t, err)
	require.FileExists(t, path)
}

func TestIncompleteTransferNeverPublishes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	path := filepath.Join(dir, "socket")
	output := filepath.Join(dir, "backup")
	ln, err := bind(ctx, path)
	require.NoError(t, err)
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Caesium-Backup", `{"bytes":4,"sha256":"incorrect"}`)
		w.Header().Set("Content-Length", "4")
		_, _ = w.Write([]byte("data"))
	})}
	defer srv.Close()
	go func() { _ = srv.Serve(ln) }()
	_, err = Backup(ctx, path, output)
	require.ErrorContains(t, err, "checksum")
	require.NoFileExists(t, output)
}

//go:build !windows

package log

import (
	"bytes"
	"os"
	"os/exec"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	if os.Getenv("CAESIUM_TEST_CRASH") == "1" {
		if err := CaptureStderr(); err != nil {
			_, _ = os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(2)
		}
		// CaptureStderr asks for a core. This child only needs the traceback
		// on the original stderr, without the crash-mode watchdog.
		debug.SetTraceback("all")
		panic("caesium-crash-marker")
	}
	os.Exit(m.Run())
}

// TestFatalTraceReachesOriginalStderr proves a fatal trace is written to the
// stderr that was current when CaptureStderr ran. Descriptor 2 is a pipe by
// then, and the goroutine that drains it does not run during a fatal signal.
func TestFatalTraceReachesOriginalStderr(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$", "-test.count=1")
	cmd.Env = append(os.Environ(), "CAESIUM_TEST_CRASH=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	require.Error(t, err)
	require.Contains(t, stderr.String(), "caesium-crash-marker")
}

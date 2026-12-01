//go:build !windows

package log

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const crashWorkers = 2048

func waitForCrash(ready *sync.WaitGroup) {
	ready.Done()
	select {}
}

func TestMain(m *testing.M) {
	if os.Getenv("CAESIUM_TEST_CRASH") == "1" {
		if err := unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{}); err != nil {
			panic(err)
		}
		ToStdout()
		if err := CaptureStderr(); err != nil {
			panic(err)
		}
		var ready sync.WaitGroup
		ready.Add(crashWorkers)
		for range crashWorkers {
			go waitForCrash(&ready)
		}
		ready.Wait()
		panic("caesium-crash-marker")
	}
	os.Exit(m.Run())
}

func TestFatalTraceReachesOriginalStderr(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$", "-test.count=1")
	cmd.Env = append(os.Environ(), "CAESIUM_TEST_CRASH=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	require.NoError(t, ctx.Err(), "child hung while writing the trace")
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.Contains(t, stderr.String(), "caesium-crash-marker")
	require.Equal(t, crashWorkers, bytes.Count(stderr.Bytes(), []byte("created by github.com/caesium-cloud/caesium/pkg/log.TestMain")))
}

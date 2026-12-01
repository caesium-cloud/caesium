//go:build !windows

package log

import (
	"bufio"
	"os"
	"regexp"
	"runtime/debug"
	"strings"

	"golang.org/x/sys/unix"
)

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// CaptureStderr redirects file descriptor 2 (stderr) through a pipe so that
// output from C libraries (e.g. libdqlite/libraft) is captured and routed
// through the structured logger instead of appearing as raw, colorized text.
//
// The original stderr fd is preserved via dup so that fatal/crash output from
// the Go runtime still reaches the terminal. The runtime writes that trace to
// file descriptor 2. Once descriptor 2 is the pipe below, a SIGSEGV traceback
// would sit unread in the pipe: the draining goroutine does not run while the
// process is dying, which is why an exit 139 left no Go trace (#600). Crash
// output is therefore also pointed at the original stderr, and the traceback
// mode is "crash" so a native fault dumps every goroutine and requests a core
// when the process's hard core limit allows one.
func CaptureStderr() error {
	// Preserve the original stderr fd for crash output.
	origFd, err := unix.Dup(int(os.Stderr.Fd()))
	if err != nil {
		return err
	}
	crashFile := os.NewFile(uintptr(origFd), "stderr-crash")
	if err := debug.SetCrashOutput(crashFile, debug.CrashOptions{}); err != nil {
		_ = crashFile.Close()
		return err
	}
	debug.SetTraceback("crash")
	raiseCoreLimit()
	// SetCrashOutput keeps its own duplicate. This one restores descriptor 2
	// if the pipe breaks during shutdown.
	restoreFd, err := unix.Dup(int(crashFile.Fd()))
	_ = crashFile.Close()
	if err != nil {
		return err
	}

	r, w, err := os.Pipe()
	if err != nil {
		_ = unix.Close(restoreFd)
		return err
	}

	// The runtime writes to fd 2 before the duplicate crash destination.
	// A full capture pipe must not block that write while Go is stopped.
	// Native diagnostics are best effort when the reader falls behind.
	writeFD := int(w.Fd())
	if err = unix.SetNonblock(writeFD, true); err == nil {
		err = unix.Dup2(writeFD, int(os.Stderr.Fd()))
	}
	if err != nil {
		_ = r.Close()
		_ = w.Close()
		_ = unix.Close(restoreFd)
		return err
	}
	_ = w.Close() // fd 2 is now the write end; close the extra copy

	go func() {
		scanner := bufio.NewScanner(r)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			// Strip ANSI escape codes.
			line = ansiPattern.ReplaceAllString(line, "")
			if line == "" {
				continue
			}
			// Infer log level from C-layer output to preserve severity.
			lowerLine := strings.ToLower(line)
			switch {
			case strings.Contains(lowerLine, "error"):
				Error("dqlite/c", "msg", line)
			case strings.Contains(lowerLine, "warn"):
				Warn("dqlite/c", "msg", line)
			case strings.Contains(lowerLine, "info"):
				Info("dqlite/c", "msg", line)
			default:
				Debug("dqlite/c", "msg", line)
			}
		}
		// If the pipe breaks (e.g. during shutdown), restore stderr.
		_ = unix.Dup2(restoreFd, 2)
		_ = unix.Close(restoreFd)
	}()

	return nil
}

// raiseCoreLimit lifts the soft core limit to the hard limit. A container
// whose hard limit is already 0 cannot produce a core; the crash file above
// is the record that still gets written.
func raiseCoreLimit() {
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_CORE, &limit); err != nil || limit.Max == 0 {
		return
	}
	limit.Cur = limit.Max
	_ = unix.Setrlimit(unix.RLIMIT_CORE, &limit)
}

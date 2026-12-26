//go:build !windows

package terminal

import (
	"bufio"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// startTestPTY launches a shell on a PTY the same way newTerminalImpl does.
func startTestPTY(t *testing.T, script string) (*unixTerminal, *bufio.Reader) {
	t.Helper()

	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = append(cmd.Env, "TERM=xterm-256color", "LANG=C.UTF-8")

	tty, err := pty.Start(cmd)
	if err != nil {
		t.Fatalf("pty.Start: %v", err)
	}
	return &unixTerminal{tty: tty, cmd: cmd}, bufio.NewReader(tty)
}

// readUntil consumes PTY output until the marker appears, so a test never races
// the shell's startup.
func readUntil(t *testing.T, r *bufio.Reader, marker string) string {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for {
		line, err := r.ReadString('\n')
		if strings.Contains(line, marker) {
			return strings.TrimSpace(line)
		}
		if err != nil {
			t.Fatalf("PTY output ended before %q: %v", marker, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q", marker)
		}
	}
}

func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

func killIfAlive(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		t.Errorf("cleanup SIGKILL %d: %v", pid, err)
	}
}

// The old teardown sent SIGTERM/SIGKILL to -pgid, which killed background jobs
// started from the Web SSH shell. A detached job must outlive the session.
// The job below stays in the shell's process group but ignores SIGHUP, which is
// what nohup-style jobs look like once the shell has forked them.
func TestCloseKeepsDetachedBackgroundJobAlive(t *testing.T) {
	term, reader := startTestPTY(t, "(trap '' HUP; exec sleep 30) >/dev/null 2>&1 &\necho JOB_PID=$!\necho READY\nsleep 30")

	line := readUntil(t, reader, "JOB_PID=")
	jobPID, err := strconv.Atoi(strings.TrimPrefix(line, "JOB_PID="))
	if err != nil {
		t.Fatalf("parse background job pid from %q: %v", line, err)
	}
	t.Cleanup(func() { killIfAlive(t, jobPID) })
	readUntil(t, reader, "READY")

	if err := term.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if !processAlive(jobPID) {
		t.Fatalf("background job %d was killed by closing the Web SSH session", jobPID)
	}
}

// The shell that owns the PTY is the session leader and must be hung up.
func TestCloseHangsUpShellSessionLeader(t *testing.T) {
	term, reader := startTestPTY(t, "echo READY\nsleep 30\necho done")
	shellPID := term.cmd.Process.Pid
	readUntil(t, reader, "READY")

	start := time.Now()
	if err := term.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > closeGracePeriod {
		t.Fatalf("shell should exit on SIGHUP before the %v grace period, took %v", closeGracePeriod, elapsed)
	}

	if processAlive(shellPID) {
		t.Fatalf("shell %d is still running after Close", shellPID)
	}
}

// A shell that ignores SIGHUP is escalated to SIGKILL, without signalling the
// rest of its process group.
func TestCloseEscalatesToSIGKILLForUnresponsiveShell(t *testing.T) {
	original := closeGracePeriod
	closeGracePeriod = 300 * time.Millisecond
	t.Cleanup(func() { closeGracePeriod = original })

	term, reader := startTestPTY(t, "trap '' HUP\necho READY\nsleep 30\necho done")
	shellPID := term.cmd.Process.Pid
	readUntil(t, reader, "READY")

	if err := term.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if processAlive(shellPID) {
		t.Fatalf("shell %d survived the SIGKILL escalation", shellPID)
	}
}

// Close is called from both the session map and the output reader, so it must
// be safe to call twice, and it must release the PTY file descriptor.
func TestCloseIsIdempotentAndReleasesPTY(t *testing.T) {
	term, reader := startTestPTY(t, "echo READY\nsleep 30\necho done")
	readUntil(t, reader, "READY")

	if err := term.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := term.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := term.Read(make([]byte, 16)); err == nil {
		t.Fatal("expected the PTY to be closed after Close")
	}
}

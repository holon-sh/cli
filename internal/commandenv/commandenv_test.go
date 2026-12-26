package commandenv

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

func TestRunStreamingLeavesWhatTheCommandLeavesRunning(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		status       int
	}{
		{"after a success", "sleep 30 & echo $!", 0},
		{"after a failure", "sleep 30 & echo $!; exit 3", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The sleep holds both writers, so held ends only once the sleep is gone.
			held, stderr, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			var stdout bytes.Buffer
			start := time.Now()
			err = RunStreaming(t.Context(), "", "sh", []string{"-c", tc.script}, nil, &stdout, stderr)
			waited, status := time.Since(start), 0
			_ = stderr.Close()
			if exit, ok := errors.AsType[*exec.ExitError](err); ok {
				err, status = nil, exit.ExitCode()
			}
			if err != nil || status != tc.status || waited > 20*time.Second {
				t.Errorf("RunStreaming = status %d, %v after %s, want status %d", status, err, waited, tc.status)
			}
			_ = held.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			if _, err := io.ReadAll(held); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("the sleep is gone: %v", err)
			}
			sleep, err := strconv.Atoi(strings.TrimSpace(stdout.String()))
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(sleep, syscall.SIGKILL); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestRunStreamingDoesNotWaitForAProcessInAnotherGroup(t *testing.T) {
	// The child holds stdout, and what the command itself printed still arrives complete.
	const script = `my $child = fork; if (!$child) { sleep 30; exit } setpgrp($child, $child); print "x" x 5_000_000`
	var stdout bytes.Buffer
	start := time.Now()
	err := RunStreaming(t.Context(), "", "perl", []string{"-e", script}, nil, &stdout, io.Discard)
	if waited := time.Since(start); err != nil || stdout.Len() != 5_000_000 || waited > 20*time.Second {
		t.Errorf("RunStreaming = %v with %d bytes of output after %s", err, stdout.Len(), waited)
	}
}

func TestRunStreamingEndsTheGroupOnACancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Both sleeps hold stderr, so held ends only once they are gone.
	held, stderr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	started := writerFunc(func(p []byte) (int, error) { cancel(); return len(p), nil })
	// The shell starts nothing after it prints: on macOS, a process that is being started as the group is ended can escape.
	err = RunStreaming(ctx, "", "sh", []string{"-c", "sleep 30 & sleep 30 & echo started; wait"}, nil, started, stderr)
	_ = stderr.Close()
	if !errors.Is(err, context.Canceled) {
		t.Errorf("RunStreaming = %v, want %v", err, context.Canceled)
	}
	_ = held.SetReadDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.ReadAll(held); err != nil {
		t.Errorf("a sleep still runs: %v", err)
	}
}

func TestRunStreamingReportsACancelDuringTheWaitForOutput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// RunStreaming cannot return before this write does, and the shell is gone once RunStreaming has waited for it.
	exited := writerFunc(func(p []byte) (int, error) {
		shell, err := strconv.Atoi(strings.TrimSpace(string(p)))
		for err == nil && syscall.Kill(shell, 0) == nil {
			time.Sleep(time.Millisecond)
		}
		cancel()
		return len(p), err
	})
	err := RunStreaming(ctx, "", "sh", []string{"-c", "sleep 30 & echo $$"}, nil, exited, io.Discard)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("RunStreaming = %v, want %v", err, context.Canceled)
	}
}

func TestRunStreamingReportsOutputThatCannotBeWritten(t *testing.T) {
	full := errors.New("no space left")
	disk := writerFunc(func([]byte) (int, error) { return 0, full })
	if err := RunStreaming(t.Context(), "", "echo", []string{"done"}, nil, disk, io.Discard); !errors.Is(err, full) {
		t.Errorf("RunStreaming = %v, want %v", err, full)
	}
}

func TestRunStreamingReportsWriteErrorWhileAChildHoldsStderr(t *testing.T) {
	t.Parallel()
	full := errors.New("no space left")
	disk := writerFunc(func([]byte) (int, error) { return 0, full })
	var stderr bytes.Buffer
	err := RunStreaming(t.Context(), "", "sh", []string{"-c", "sleep 30 >/dev/null & echo $! >&2; echo done"}, nil, disk, &stderr)
	sleep, parseErr := strconv.Atoi(strings.TrimSpace(stderr.String()))
	if parseErr != nil {
		t.Fatalf("parse sleep pid %q: %v", stderr.String(), parseErr)
	}
	_ = syscall.Kill(sleep, syscall.SIGKILL)
	if !errors.Is(err, full) {
		t.Errorf("RunStreaming = %v, want %v", err, full)
	}
}

func TestRunStreamingDoesNotTruncateASlowWriter(t *testing.T) {
	t.Parallel()
	var got bytes.Buffer
	slow := writerFunc(func(p []byte) (int, error) { time.Sleep(1200 * time.Millisecond); return got.Write(p) })
	if err := RunStreaming(t.Context(), "", "perl", []string{"-e", `print "x" x 50_000`}, nil, slow, io.Discard); err != nil || got.Len() != 50_000 {
		t.Errorf("RunStreaming = %v with %d bytes, want 50000", err, got.Len())
	}
}

func TestRunStreamingSharesOnePipeForSameWriter(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := RunStreaming(t.Context(), "", "sh", []string{"-c", "echo out; echo err >&2"}, nil, &buf, &buf); err != nil ||
		!strings.Contains(buf.String(), "out\n") || !strings.Contains(buf.String(), "err\n") {
		t.Errorf("RunStreaming = %v, output = %q", err, buf.String())
	}
}

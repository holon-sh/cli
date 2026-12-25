package commandenv

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestRunStreamingEndsWhatTheCommandLeavesBehind(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		status       int
	}{
		{"after a success", "sleep 60 & echo done", 0},
		{"after a failure", "sleep 60 & echo done; exit 3", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The sleep holds both writers, so held ends only once the sleep is gone.
			held, stderr, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			if err := held.SetReadDeadline(time.Now().Add(20 * time.Second)); err != nil {
				t.Fatal(err)
			}
			var stdout bytes.Buffer
			returned := make(chan error, 1)
			go func() {
				returned <- RunStreaming(t.Context(), "", "sh", []string{"-c", tc.script}, nil, &stdout, stderr)
				_ = stderr.Close()
			}()
			if _, err := io.ReadAll(held); err != nil {
				t.Fatalf("the sleep still runs: %v", err)
			}
			err, status := <-returned, 0
			if exit, ok := errors.AsType[*exec.ExitError](err); ok {
				err, status = nil, exit.ExitCode()
			}
			if err != nil || status != tc.status || stdout.String() != "done\n" {
				t.Errorf("RunStreaming = status %d, %v with output %q, want status %d", status, err, &stdout, tc.status)
			}
		})
	}
}

func TestRunStreamingDoesNotWaitForAProcessInAnotherGroup(t *testing.T) {
	const script = `my $child = fork; if (!$child) { sleep 30; exit } setpgrp($child, $child); print "done\n"`
	var stdout bytes.Buffer
	start := time.Now()
	err := RunStreaming(t.Context(), "", "perl", []string{"-e", script}, nil, &stdout, io.Discard)
	if waited := time.Since(start); err != nil || stdout.String() != "done\n" || waited > 20*time.Second {
		t.Errorf("RunStreaming = %v with output %q after %s", err, &stdout, waited)
	}
}

func TestRunStreamingReportsOutputThatCannotBeWritten(t *testing.T) {
	full := errors.New("no space left")
	reader, stdout := io.Pipe()
	_ = reader.CloseWithError(full)
	if err := RunStreaming(t.Context(), "", "echo", []string{"done"}, nil, stdout, io.Discard); !errors.Is(err, full) {
		t.Errorf("RunStreaming = %v, want %v", err, full)
	}
}

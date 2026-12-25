package commandenv

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// RunEach runs commands in dir in order, naming each on stderr after label, and stops at the first that fails.
func RunEach(ctx context.Context, dir, label string, commands [][]string, env []string, stderr io.Writer) error {
	for _, command := range commands {
		fmt.Fprintf(stderr, "%s: %s\n", label, strings.Join(command, " "))
		if err := RunStreaming(ctx, dir, command[0], command[1:], env, stderr, stderr); err != nil {
			return fmt.Errorf("%s in %s: %w", strings.Join(command, " "), dir, err)
		}
	}
	return nil
}

// RunStreaming runs a command in a process group of its own. What the command leaves running in that group is ended when
// the command returns, and does not fail it.
func RunStreaming(ctx context.Context, dir, executable string, args []string, env []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, env, stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	endGroup := func() error {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return nil
	}
	// Once the command has exited, ctx no longer ends the wait for its output, which a process it left behind may hold
	// open.
	cmd.Cancel, cmd.WaitDelay = endGroup, time.Second
	err := cmd.Start()
	if err == nil {
		// The ID of the group is free for other processes once the command has exited and the group is empty, so the group
		// is ended before the wait for the rest of the output.
		var state *os.ProcessState
		state, err = cmd.Process.Wait()
		_ = endGroup()
		_ = cmd.Wait()
		if err == nil && !state.Success() {
			err = &exec.ExitError{ProcessState: state}
		}
	}
	if err != nil {
		return cmp.Or(ctx.Err(), fmt.Errorf("%s: %w", executable, err))
	}
	return nil
}

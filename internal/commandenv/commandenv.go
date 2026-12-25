package commandenv

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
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

// RunStreaming runs a command in a process group of its own, which a cancel ends. What the command itself leaves running
// keeps running, and holds up the return for at most a second.
func RunStreaming(ctx context.Context, dir, executable string, args []string, env []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, env, stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return nil
	}
	// A process that the command leaves running may hold its output open, and once the command itself has exited, ctx no
	// longer ends the wait for that output.
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = ctx.Err()
	}
	if err != nil {
		return cmp.Or(ctx.Err(), fmt.Errorf("%s: %w", executable, err))
	}
	return nil
}

package commandenv

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
)

func Value(env []string, key string) string {
	for _, entry := range slices.Backward(env) {
		if value, ok := strings.CutPrefix(entry, key+"="); ok {
			return value
		}
	}
	return ""
}

func Environ(extra []string) []string { return append(os.Environ(), extra...) }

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

func RunStreaming(ctx context.Context, dir, executable string, args []string, env []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir = dir
	cmd.Cancel = func() error {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return nil
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%s: %w", executable, err)
	}
	return nil
}

package commandenv

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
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
// keeps running, and holds up the return for at most a second of idle output.
func RunStreaming(ctx context.Context, dir, executable string, args []string, env []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir, cmd.Env, cmd.SysProcAttr = dir, env, &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); return nil }

	type stream struct {
		r, w *os.File
		dst  io.Writer
		err  error
	}
	var streams []*stream
	bind := func(dst io.Writer) (io.Writer, error) {
		if _, ok := dst.(*os.File); dst == nil || ok {
			return dst, nil
		}
		for _, s := range streams {
			if reflect.TypeOf(s.dst) == reflect.TypeOf(dst) && reflect.ValueOf(s.dst).Comparable() && s.dst == dst {
				return s.w, nil
			}
		}
		r, w, err := os.Pipe()
		if err == nil {
			streams = append(streams, &stream{r: r, w: w, dst: dst})
		}
		return w, err
	}

	var err error
	if cmd.Stdout, err = bind(stdout); err == nil {
		cmd.Stderr, err = bind(stderr)
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		for _, s := range streams {
			_, _ = s.w.Close(), s.r.Close()
		}
		return cmp.Or(ctx.Err(), fmt.Errorf("%s: %w", executable, err))
	}

	var mu sync.Mutex
	var exited, stopped bool
	var wg sync.WaitGroup
	for _, s := range streams {
		_ = s.w.Close()
		wg.Go(func() {
			defer s.r.Close()
			buf := make([]byte, 32*1024)
			for {
				mu.Lock()
				if exited {
					if stopped || ctx.Err() != nil {
						mu.Unlock()
						return
					}
					_ = s.r.SetReadDeadline(time.Now().Add(time.Second))
				}
				mu.Unlock()

				n, rerr := s.r.Read(buf)
				if n > 0 {
					if nw, werr := s.dst.Write(buf[:n]); werr != nil || nw != n {
						s.err = cmp.Or(werr, io.ErrShortWrite)
						return
					}
				}
				if errors.Is(rerr, io.EOF) || errors.Is(rerr, os.ErrDeadlineExceeded) {
					return
				}
				if rerr != nil {
					s.err = rerr
					return
				}
			}
		})
	}

	cmdErr := cmd.Wait()
	if len(streams) > 0 {
		setDeadlines := func(stop bool, t time.Time) {
			mu.Lock()
			exited, stopped = true, stopped || stop
			for _, s := range streams {
				_ = s.r.SetReadDeadline(t)
			}
			mu.Unlock()
		}
		setDeadlines(false, time.Now().Add(time.Second))
		defer context.AfterFunc(ctx, func() { setDeadlines(true, time.Now()) })()
		wg.Wait()
	}

	for _, s := range streams {
		err = cmp.Or(err, s.err)
	}
	if err = cmp.Or(ctx.Err(), err, cmdErr); err != nil {
		return cmp.Or(ctx.Err(), fmt.Errorf("%s: %w", executable, err))
	}
	return nil
}

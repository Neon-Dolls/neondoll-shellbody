package process

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// runCommand owns cancellation rather than letting os/exec kill only the
// group leader. The leader remains waitable until the last possible group
// signal, so its PID cannot be recycled as an unrelated process group's ID.
func runCommand(ctx context.Context, cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = nil

	// Own the pipe endpoints so we can interrupt copying even if a descendant
	// has inherited a descriptor and escaped the process group.
	var hostEnds, childEnds []*os.File
	var copies []func() error
	defer func() {
		for _, f := range hostEnds {
			_ = f.Close()
		}
		for _, f := range childEnds {
			_ = f.Close()
		}
	}()
	if src := cmd.Stdin; src != nil {
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		hostEnds, childEnds = append(hostEnds, w), append(childEnds, r)
		cmd.Stdin = r
		copies = append(copies, func() error {
			defer w.Close()
			_, err := io.Copy(w, src)
			if errors.Is(err, syscall.EPIPE) {
				return nil // Command exited without consuming all input.
			}
			return err
		})
	}
	for _, dst := range []*io.Writer{&cmd.Stdout, &cmd.Stderr} {
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		hostEnds, childEnds = append(hostEnds, r), append(childEnds, w)
		output := *dst
		*dst = w
		copies = append(copies, func() error {
			_, err := io.Copy(output, r)
			return err
		})
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	for _, f := range childEnds {
		_ = f.Close()
	}
	results := make(chan error, len(copies)+1)
	for _, copyStream := range copies {
		go func() { results <- copyStream() }()
	}
	go func() {
		var info unix.Siginfo
		for {
			err := unix.Waitid(unix.P_PID, cmd.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
			if err != unix.EINTR {
				results <- err
				return
			}
		}
	}()

	var streamErr error
	kill := func() {
		_ = unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		// The direct child may have moved to another process group.
		_ = cmd.Process.Kill()
	}
	cancelled := ctx.Done()
	for pending := len(copies) + 1; pending > 0; {
		select {
		case err := <-results:
			if streamErr == nil {
				streamErr = err
			}
			pending--
		case <-cancelled:
			kill()
			for _, f := range hostEnds {
				_ = f.Close()
			}
			cancelled = nil
		}
	}
	// If cancellation raced the final completion notification, still signal
	// the group before reaping the leader. Never signal by numeric PGID later.
	ctxErr := ctx.Err()
	if ctxErr != nil && cancelled != nil {
		kill()
	}
	waitErr := cmd.Wait()
	if ctxErr != nil {
		return ctxErr
	}
	if waitErr != nil {
		return waitErr
	}
	return streamErr
}

//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package localchat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const startDaemonHint = "neondoll-shellbody daemon --core-url wss://core.example.com/ws"

// Attach verifies the owner-only socket path, then copies terminal bytes to
// the daemon and daemon text to out unchanged.
// Cancellation, input EOF, and a lost socket are normal detaches. EOF sends
// the bytes already read, without adding a newline or waiting for a reply.
// Attach never closes in or out. A read blocked in caller-owned in may finish
// after Attach returns; callers using a pipe can close it to release the read.
// Writes to out are synchronous; a caller-owned blocked write must be released
// by the caller before Attach can return.
func Attach(ctx context.Context, path string, in io.Reader, out io.Writer) error {
	if ctx.Err() != nil {
		return nil
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("local chat socket must be an absolute path: %q", path)
	}
	verifiedPath, err := trustedSocketPath(filepath.Clean(path))
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, os.ErrNotExist) {
			return daemonUnavailable(path, err)
		}
		return fmt.Errorf("refusing to connect to local chat socket %q: %w", path, err)
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", verifiedPath)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return daemonUnavailable(path, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	inputDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, terminalInput{in})
		inputDone <- detachError(err)
		_ = conn.Close() // Wake the network read immediately, even on EOF.
	}()

	if _, err := io.Copy(terminalOutput{out}, conn); detachError(err) != nil {
		return err
	}
	select {
	case err := <-inputDone:
		return err
	default:
		return nil // The server disconnected or the context was canceled.
	}
}

func daemonUnavailable(path string, err error) error {
	return fmt.Errorf("local chat daemon unavailable at %q: %w; start it with: %s", path, err, startDaemonHint)
}

func trustedSocketPath(path string) (string, error) {
	dir, err := resolveSocketDir(filepath.Dir(path), true)
	if err != nil {
		return "", err
	}
	_, dirErr := checkSocketDir(dir, true)
	// Dial the canonical path, not an alias an untrusted user might change.
	path = filepath.Join(dir, filepath.Base(path))
	var stat unix.Stat_t
	err = unix.Lstat(path, &stat)
	if errors.Is(err, os.ErrNotExist) {
		return "", err // No endpoint to trust; report how to start the daemon.
	}
	if dirErr != nil {
		return "", dirErr
	}
	if err != nil {
		return "", err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFSOCK || stat.Uid != uint32(os.Geteuid()) || stat.Mode&0777 != 0600 {
		return "", fmt.Errorf("path must be a Unix socket owned by the current user with mode 0600")
	}
	return path, nil
}

// Preserve the origin of copy errors: an EPIPE on stdout is actionable; an
// EPIPE on the daemon socket simply means the daemon disconnected.
type terminalError struct {
	op  string
	err error
}

func (e *terminalError) Error() string { return e.op + ": " + e.err.Error() }
func (e *terminalError) Unwrap() error { return e.err }

type terminalInput struct{ io.Reader }

func (r terminalInput) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return n, io.EOF
		}
		return n, &terminalError{"read terminal input", err}
	}
	return n, nil
}

type terminalOutput struct{ io.Writer }

func (w terminalOutput) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if err != nil {
		return n, &terminalError{"write terminal output", err}
	}
	return n, nil
}

func detachError(err error) error {
	var local *terminalError
	if errors.As(err, &local) {
		return err
	}
	if errors.Is(err, net.ErrClosed) || errors.Is(err, unix.EPIPE) ||
		errors.Is(err, unix.ECONNRESET) || errors.Is(err, unix.ECONNABORTED) || errors.Is(err, unix.ENOTCONN) {
		return nil
	}
	return err
}

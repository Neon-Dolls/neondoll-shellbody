//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package localchat

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func setupAttach(t *testing.T) (string, *net.UnixListener) {
	t.Helper()
	path := testSocketPath(t)
	ln, cleanup, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	if err := ln.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return path, ln
}

func startAttach(t *testing.T, ln *net.UnixListener, path string, in io.Reader, out io.Writer) (*net.UnixConn, context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- Attach(ctx, path, in, out) }()
	conn, err := ln.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn, cancel, done
}

func awaitDetach(t *testing.T, done <-chan error, want error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, want) {
			t.Fatalf("Attach error = %v; want %v", err, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("attach did not detach")
	}
}

func TestAttachRawDuplexUntilServerCloses(t *testing.T) {
	path, ln := setupAttach(t)
	input, keyboard := io.Pipe()
	defer input.Close()
	defer keyboard.Close()
	output, terminal := io.Pipe()
	defer output.Close()
	defer terminal.Close()
	conn, _, done := startAttach(t, ln, path, input, terminal)
	const typed = "test\r\n/close\n"
	if _, err := io.WriteString(keyboard, typed); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(typed))
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != typed {
		t.Fatalf("server read %q, %v; want %q", got, err, typed)
	}
	const reply = "hello\n"
	if _, err := io.WriteString(conn, reply); err != nil {
		t.Fatal(err)
	}
	read := make(chan string, 1)
	go func() {
		got := make([]byte, len(reply))
		if _, err := io.ReadFull(output, got); err == nil {
			read <- string(got)
		}
	}()
	select {
	case got := <-read:
		if got != reply {
			t.Fatalf("terminal read %q; want %q", got, reply)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("terminal did not receive server reply")
	}
	_ = conn.Close()
	awaitDetach(t, done, nil)
}

func TestAttachEOFDetachesWithoutWaitingForReply(t *testing.T) {
	path, ln := setupAttach(t)
	const typed = "one line\nunterminated bytes"
	conn, _, done := startAttach(t, ln, path, strings.NewReader(typed), io.Discard)
	if got, err := io.ReadAll(conn); err != nil || string(got) != typed {
		t.Fatalf("server read %q, %v; want %q", got, err, typed)
	}
	awaitDetach(t, done, nil)
}

func TestAttachCancellationDetachesWhileInputIsBlocked(t *testing.T) {
	path, ln := setupAttach(t)
	input, keyboard := io.Pipe()
	defer input.Close()
	defer keyboard.Close()
	started := make(chan struct{})
	conn, cancel, done := startAttach(t, ln, path, readerFunc(func(p []byte) (int, error) {
		close(started)
		return input.Read(p)
	}), io.Discard)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("attach did not read input")
	}
	cancel()
	awaitDetach(t, done, nil)
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("server read after cancellation: %v; want EOF", err)
	}
}

func TestAttachUnavailableHintsHowToStartDaemon(t *testing.T) {
	path := testSocketPath(t)
	if err := os.Chmod(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	err := Attach(context.Background(), path, strings.NewReader(""), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "neondoll-shellbody daemon --core-url wss://core.example.com/ws") {
		t.Fatalf("missing daemon start hint: %v", err)
	}
}

func TestAttachSurfacesInputError(t *testing.T) {
	path, ln := setupAttach(t)
	_, _, done := startAttach(t, ln, path, readerFunc(func([]byte) (int, error) {
		return 0, unix.EPIPE
	}), io.Discard)
	awaitDetach(t, done, unix.EPIPE)
}

func TestAttachSurfacesOutputError(t *testing.T) {
	path, ln := setupAttach(t)
	input, keyboard := io.Pipe()
	defer input.Close()
	defer keyboard.Close()
	conn, _, done := startAttach(t, ln, path, input, writerFunc(func([]byte) (int, error) {
		return 0, unix.EPIPE
	}))
	if _, err := io.WriteString(conn, "reply\n"); err != nil {
		t.Fatal(err)
	}
	awaitDetach(t, done, unix.EPIPE)
}

func TestAttachRejectsUntrustedSocketBeforeConnecting(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*testing.T, string) (string, error)
	}{
		{"shared socket", func(t *testing.T, path string) (string, error) {
			return path, os.Chmod(path, 0660)
		}},
		{"shared parent", func(t *testing.T, path string) (string, error) {
			return path, os.Chmod(filepath.Dir(path), 0755)
		}},
		{"symlink endpoint", func(t *testing.T, path string) (string, error) {
			alias := path + ".link"
			return alias, os.Symlink(path, alias)
		}},
		{"symlink parent", func(t *testing.T, path string) (string, error) {
			alias := filepath.Join(filepath.Dir(testSocketPath(t)), "alias")
			return filepath.Join(alias, filepath.Base(path)), os.Symlink(filepath.Dir(path), alias)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, ln := setupAttach(t)
			path, err := tc.alter(t, path)
			if err != nil {
				t.Fatal(err)
			}
			if err := Attach(context.Background(), path, strings.NewReader("stay private\n"), io.Discard); err == nil {
				t.Fatal("Attach trusted an unsafe socket path")
			}
			if err := ln.SetDeadline(time.Now().Add(25 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			conn, err := ln.AcceptUnix()
			if err == nil {
				_ = conn.Close()
				t.Fatal("Attach connected before checking whether the socket was trusted")
			}
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("AcceptUnix: %v; want deadline exceeded", err)
			}
		})
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

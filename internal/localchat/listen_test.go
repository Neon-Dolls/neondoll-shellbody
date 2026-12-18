//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package localchat

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func testSocketPath(t *testing.T) string {
	t.Helper()
	// Unix socket paths have a small fixed limit; Go's test dirs can exceed it.
	dir, err := os.MkdirTemp("", "lc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "chat.sock")
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode(); got != want {
		t.Fatalf("%s: mode %v; want %v", path, got, want)
	}
}

func TestListenPrivateAndCleanup(t *testing.T) {
	path := filepath.Join(filepath.Dir(testSocketPath(t)), "run", "chat.sock")
	ln, cleanup, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	assertMode(t, filepath.Dir(path), os.ModeDir|0700)
	assertMode(t, path, os.ModeSocket|0600)
	cleanup()
	cleanup()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket remains after cleanup: %v", err)
	}
	if _, err := ln.AcceptUnix(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("AcceptUnix after cleanup: %v", err)
	}
	_, restartCleanup, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restartCleanup)
	cleanup() // The old cleanup cannot unlink the new listener.
	assertMode(t, path, os.ModeSocket|0600)
}

func TestConcurrentListenSingleOwner(t *testing.T) {
	path := testSocketPath(t)
	var wg sync.WaitGroup
	winners := make(chan func(), 8)
	for i := 0; i < cap(winners); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, cleanup, err := Listen(path); err == nil {
				winners <- cleanup
			}
		}()
	}
	wg.Wait()
	close(winners)
	count := 0
	for cleanup := range winners {
		t.Cleanup(cleanup)
		count++
	}
	if count != 1 {
		t.Fatalf("%d concurrent binds succeeded, want 1", count)
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("winning socket must remain reachable: %v", err)
	}
	_ = conn.Close()
}

func TestListenUnderPrivateAncestor(t *testing.T) {
	private := filepath.Dir(testSocketPath(t))
	shared := filepath.Join(private, "shared")
	if err := os.Mkdir(shared, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0775); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(shared, "run", "chat.sock")
	_, cleanup, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	assertMode(t, path, os.ModeSocket|0600)
}

func TestListenRecoversStaleButNotLiveSocket(t *testing.T) {
	path := testSocketPath(t)
	first, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	first.SetUnlinkOnClose(false)
	if _, cleanup, err := Listen(path); err == nil {
		cleanup()
		t.Fatal("replaced live listener without a lock file")
	}
	_ = first.Close()
	_, cleanup, err := Listen(path)
	if err != nil {
		t.Fatalf("did not recover a stale socket: %v", err)
	}
	defer cleanup()
	assertMode(t, path, os.ModeSocket|0600)
}

func TestListenRejectsUnsafePaths(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, string) string
	}{
		{"shared parent", func(t *testing.T, path string) string {
			if err := os.Chmod(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			return path
		}},

		{"regular file", func(t *testing.T, path string) string {
			if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			return path
		}},
		{"socket symlink", func(t *testing.T, path string) string {
			if err := os.Symlink(path+".missing", path); err != nil {
				t.Fatal(err)
			}
			return path
		}},
		{"lock symlink", func(t *testing.T, path string) string {
			if err := os.Symlink(path+".missing", path+".lock"); err != nil {
				t.Fatal(err)
			}
			return path + ".lock"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := testSocketPath(t)
			entry := tc.setup(t, path)

			if tc.name == "shared parent" {
				entry = filepath.Dir(path)
			}
			before, err := os.Lstat(entry)
			if err != nil {
				t.Fatal(err)
			}
			if _, cleanup, err := Listen(path); err == nil {
				cleanup()
				t.Fatal("accepted unsafe path")
			}
			after, err := os.Lstat(entry)
			if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() {
				t.Fatalf("refusal modified existing entry: %v", err)
			}
		})
	}
}

func TestListenCleanupPreservesReplacement(t *testing.T) {
	path := testSocketPath(t)
	_, cleanup, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	cleanup()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "replacement" {
		t.Fatalf("replacement removed or modified: %q, %v", got, err)
	}
}

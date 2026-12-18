//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package localchat

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Listen binds a filesystem Unix socket in a private, owner-owned directory.
// It holds the adjacent .lock file until cleanup. Call cleanup (not just
// listener.Close) to release the lock and remove the socket. The lock file
// stays in place so competing processes always lock the same inode.
func Listen(path string) (*net.UnixListener, func(), error) {
	if !filepath.IsAbs(path) || filepath.Base(path) == string(filepath.Separator) {
		return nil, nil, fmt.Errorf("local chat socket must be an absolute file path: %q", path)
	}
	path = filepath.Clean(path)
	dir, err := ensureSocketDir(filepath.Dir(path), true)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare local chat socket: %w", err)
	}
	path = filepath.Join(dir, filepath.Base(path))
	fd, err := lockSocket(path + ".lock")
	if err != nil {
		return nil, nil, err
	}
	locked := true
	defer func() {
		if locked {
			_ = unix.Close(fd)
		}
	}()
	if err := removeStaleSocket(path); err != nil {
		return nil, nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, nil, err
	}
	ln.SetUnlinkOnClose(false) // Only our cleanup may unlink, while holding the lock.
	bound, err := os.Lstat(path)
	if err != nil {
		_ = ln.Close()
		return nil, nil, fmt.Errorf("stat bound local chat socket: %w", err)
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			defer unix.Close(fd)
			_ = ln.Close()
			_ = removeSameFile(path, bound)
		})
	}
	locked = false // Cleanup now owns the lock descriptor.
	if err := os.Chmod(path, 0600); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("set local chat socket permissions: %w", err)
	}
	return ln, cleanup, nil
}

// Resolve aliases such as macOS /tmp, but do not accept a symlink as the
// private leaf directory.
func resolveSocketDir(dir string, private bool) (string, error) {
	if private {
		info, err := os.Lstat(dir)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("local chat socket directory must not be a symlink: %q", dir)
		}
	}
	return filepath.EvalSymlinks(dir)
}

// Create missing directories only under trusted ancestors.
func ensureSocketDir(dir string, private bool) (string, error) {
	resolved, err := resolveSocketDir(dir, private)
	if errors.Is(err, os.ErrNotExist) && dir != filepath.Dir(dir) {
		parent, err := ensureSocketDir(filepath.Dir(dir), false)
		if err != nil {
			return "", err
		}
		resolved = filepath.Join(parent, filepath.Base(dir))
		if err := os.Mkdir(resolved, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	if _, err := checkSocketDir(resolved, private); err != nil {
		return "", err
	}
	return resolved, nil
}

func checkSocketDir(dir string, private bool) (protected bool, err error) {
	// Check from the root down so untrusted users cannot exchange a component
	// after it is checked. A sticky parent (e.g. /tmp) protects owned entries.
	if parent := filepath.Dir(dir); parent != dir {
		protected, err = checkSocketDir(parent, false)
		if err != nil {
			return false, err
		}
	}
	var stat unix.Stat_t
	if err := unix.Lstat(dir, &stat); err != nil {
		return false, err
	}
	owner := stat.Uid == uint32(os.Geteuid())
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR || (!owner && stat.Uid != 0) ||
		(!protected && stat.Mode&0022 != 0 && stat.Mode&unix.S_ISVTX == 0) {
		return false, fmt.Errorf("unsafe local chat socket directory %q", dir)
	}
	if private && (!owner || stat.Mode&0777 != 0700) {
		return false, fmt.Errorf("local chat socket directory %q must be owned by the current user and have mode 0700", dir)
	}
	// No untrusted process can traverse an ancestor without group/other search
	// permission, regardless of the mode bits further down the tree.
	return protected || stat.Mode&0011 == 0, nil
}

func lockSocket(path string) (int, error) {
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return -1, fmt.Errorf("open local chat lock %q: %w", path, err)
	}
	var stat unix.Stat_t
	if err = unix.Fstat(fd, &stat); err == nil {
		if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Uid != uint32(os.Geteuid()) ||
			stat.Mode&0077 != 0 || stat.Nlink != 1 {
			err = fmt.Errorf("unsafe local chat lock file")
		} else {
			for {
				err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
				if !errors.Is(err, unix.EINTR) {
					break
				}
			}
		}
	}
	if err != nil {
		_ = unix.Close(fd)
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return -1, fmt.Errorf("local chat daemon already holds lock %q: %w", path, err)
		}
		return -1, fmt.Errorf("lock local chat socket using %q: %w", path, err)
	}
	return fd, nil
}

func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to replace non-socket %q", path)
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		_ = conn.Close()
		return fmt.Errorf("local chat socket already serving at %q", path)
	}
	if !errors.Is(err, unix.ECONNREFUSED) {
		return fmt.Errorf("cannot establish that local chat socket %q is stale: %w", path, err)
	}
	if err := removeSameFile(path, info); err != nil {
		return fmt.Errorf("remove stale local chat socket %q: %w", path, err)
	}
	return nil
}

func removeSameFile(path string, expected os.FileInfo) error {
	current, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(expected, current) {
		return fmt.Errorf("socket path was replaced")
	}
	return os.Remove(path)
}

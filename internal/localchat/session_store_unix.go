//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package localchat

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

const sessionFilename = "chat-session.json"
const maxSessionRecord = 16 << 10

type sessionRecord struct {
	Version int `json:"version"`
	SessionBinding
	SessionID string `json:"session_id"`
}

// OpenSessionStore locks the enrolled state directory for one daemon, even if
// different socket paths are used. The lock stays held until Close is called.
func OpenSessionStore(dir string, binding SessionBinding) (*SessionStore, string, error) {
	if binding.BodyID == "" || binding.CoreID == "" || binding.BodyKey == "" || binding.CoreKey == "" {
		return nil, "", errors.New("chat state requires enrolled Body and Core identities")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, "", err
	}
	path, err := resolveSocketDir(abs, true)
	if err != nil {
		return nil, "", err
	}
	if _, err := checkSocketDir(path, false); err != nil {
		return nil, "", err
	}
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return nil, "", err
	}
	if st.Uid != uint32(os.Geteuid()) || st.Mode&0022 != 0 {
		return nil, "", fmt.Errorf("chat state directory %q must be owned by the current user and not group/world writable", path)
	}

	dfd, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	filename := filepath.Join(path, sessionFilename)
	lock, err := lockSocket(filename + ".lock")
	if err != nil {
		_ = dfd.Close()
		return nil, "", err
	}
	closeStore := sync.OnceFunc(func() { _ = dfd.Close(); _ = unix.Close(lock) })
	sid, err := loadSessionID(filename, binding)
	if err != nil {
		closeStore()
		return nil, "", fmt.Errorf("load %s: %w", filename, err)
	}
	return &SessionStore{
		Close: closeStore,
		Update: func(previous, next string) error {
			current, err := loadSessionID(filename, binding)
			if err != nil {
				return err
			}
			if current != previous {
				return errors.New("saved conversation does not match the session being replaced or closed")
			}
			if next == "" {
				if err := os.Remove(filename); err != nil {
					return err
				}
			} else {
				data, err := json.Marshal(sessionRecord{Version: 1, SessionBinding: binding, SessionID: next})
				if err != nil {
					return err
				}
				if len(data) > maxSessionRecord {
					return errors.New("chat session record is too large")
				}
				if err := writeSessionID(filename, data); err != nil {
					return err
				}
			}
			return dfd.Sync()
		},
	}, sid, nil
}

func loadSessionID(path string, binding SessionBinding) (string, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return "", err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0777 != 0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 {
		return "", errors.New("chat session record must be a singly linked, owner-only regular file (0600)")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSessionRecord+1))
	if err != nil {
		return "", err
	}
	var rec sessionRecord
	if len(data) > maxSessionRecord || json.Unmarshal(data, &rec) != nil || rec.Version != 1 || rec.SessionID == "" {
		return "", errors.New("invalid chat session record")
	}
	if rec.SessionBinding != binding {
		return "", errors.New("saved chat session belongs to a different Body or Core identity")
	}
	return rec.SessionID, nil
}

func writeSessionID(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".chat-session-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := f.Chmod(0600); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

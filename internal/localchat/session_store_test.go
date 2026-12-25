//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package localchat

import (
	"os"
	"path/filepath"
	"testing"
)

var testBinding = SessionBinding{"body-a", "core-a", "body-key", "core-key"}

func privateSessionTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSessionStoreRoundTrip(t *testing.T) {
	dir := privateSessionTestDir(t)
	open := func(want string) *SessionStore {
		t.Helper()
		s, got, err := OpenSessionStore(dir, testBinding)
		if err != nil || got != want {
			t.Fatalf("open: SID %q, error %v, want %q", got, err, want)
		}
		t.Cleanup(s.Close)
		return s
	}
	s := open("")
	if err := s.Update("", "sid-one"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, sessionFilename))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("session info = %v, error = %v; want mode 0600", info, err)
	}
	if other, _, err := OpenSessionStore(dir, testBinding); err == nil {
		other.Close()
		t.Fatal("second daemon acquired the same state")
	}
	s.Close()
	s = open("sid-one")
	if err := s.Update("sid-one", "sid-two"); err != nil {
		t.Fatal(err)
	}
	if err := s.Update("sid-one", ""); err == nil {
		t.Fatal("stale clear was accepted")
	}
	s.Close()
	s = open("sid-two")
	if err := s.Update("sid-two", ""); err != nil {
		t.Fatal(err)
	}
	s.Close()
	open("")
}

func TestSessionStoreRejectsOtherEnrollment(t *testing.T) {
	dir := privateSessionTestDir(t)
	s, _, err := OpenSessionStore(dir, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	err = s.Update("", "sid-one")
	s.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, wrong := range []SessionBinding{
		{"body-b", "core-a", "body-key", "core-key"},
		{"body-a", "core-b", "body-key", "core-key"},
		{"body-a", "core-a", "other-body-key", "core-key"},
		{"body-a", "core-a", "body-key", "other-core-key"},
	} {
		if other, sid, err := OpenSessionStore(dir, wrong); err == nil || sid != "" {
			if other != nil {
				other.Close()
			}
			t.Fatalf("other enrollment was accepted: sid=%q, error=%v", sid, err)
		}
	}
}

func TestSessionStoreRejectsUnsafeOrInvalidState(t *testing.T) {
	for _, name := range []string{"corrupt", "permissions", "symlink", "hardlink", "shared-dir"} {
		t.Run(name, func(t *testing.T) {
			dir := privateSessionTestDir(t)
			path := filepath.Join(dir, sessionFilename)
			var err error
			switch name {
			case "corrupt":
				err = os.WriteFile(path, []byte("{"), 0600)
			case "permissions":
				err = os.WriteFile(path, nil, 0644)
				if err == nil {
					err = os.Chmod(path, 0644)
				}
			case "symlink":
				err = os.Symlink("missing", path)
			case "hardlink":
				original := filepath.Join(dir, "original")
				err = os.WriteFile(original, nil, 0600)
				if err == nil {
					err = os.Link(original, path)
				}
			case "shared-dir":
				err = os.Chmod(dir, 0770)
			}
			if err != nil {
				t.Fatal(err)
			}
			if s, sid, err := OpenSessionStore(dir, testBinding); err == nil || sid != "" {
				if s != nil {
					s.Close()
				}
				t.Fatalf("accepted unsafe state: SID %q, error %v", sid, err)
			}
		})
	}
}

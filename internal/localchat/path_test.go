package localchat

import (
	"path/filepath"
	"runtime"
	"testing"
)

func TestSocketPath(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	configDir := filepath.Join(t.TempDir(), "config")
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("HOME", configDir)
	t.Setenv("APPDATA", configDir)
	t.Setenv("home", configDir)
	override := filepath.Join(t.TempDir(), "custom.sock")
	t.Setenv("NEONDOLL_SHELLBODY_SOCKET", override)
	check := func(want string) {
		t.Helper()
		if got, err := SocketPath(); err != nil || got != want {
			t.Fatalf("SocketPath() = %q, %v; want %q", got, err, want)
		}
	}
	check(override)
	t.Setenv("NEONDOLL_SHELLBODY_SOCKET", "relative.sock")
	if _, err := SocketPath(); err == nil {
		t.Fatal("relative override accepted")
	}
	t.Setenv("NEONDOLL_SHELLBODY_SOCKET", "")
	check(filepath.Join(runtimeDir, "neondoll-shellbody", "chat.sock"))
	t.Setenv("XDG_RUNTIME_DIR", "relative-runtime")
	if _, err := SocketPath(); err == nil {
		t.Fatal("relative runtime directory accepted")
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	switch runtime.GOOS {
	case "darwin", "ios":
		configDir = filepath.Join(configDir, "Library", "Application Support")
	case "plan9":
		configDir = filepath.Join(configDir, "lib")
	}
	check(filepath.Join(configDir, "neondoll-shellbody", "run", "chat.sock"))
}

package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultRequiresLocalDaemon(t *testing.T) {
	t.Setenv("NEONDOLL_SHELLBODY_SOCKET", filepath.Join(t.TempDir(), "absent.sock"))
	err := run(nil)
	if err == nil || !strings.Contains(err.Error(), "neondoll-shellbody daemon") {
		t.Fatalf("no-argument CLI must suggest starting daemon, got %v", err)
	}
}

func TestDaemonRequiresCoreEndpoint(t *testing.T) {
	err := run([]string{"daemon"})
	if err == nil || !strings.Contains(err.Error(), "--core-url") {
		t.Fatalf("missing Core endpoint: got %v", err)
	}
}

package process

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCancelWithInheritedOutputPipes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	marker := filepath.Join(t.TempDir(), "pids")
	done := make(chan error, 1)
	go func() {
		// The shell exits, but a same-group child holds its pipes open.
		_, _, _, err := NewExecutor().Execute(ctx, "sh", []string{"-c", `sleep 60 & echo "$$ $!" > "$1.tmp"; mv "$1.tmp" "$1"`, "sh", marker}, nil, "", "", 0)
		done <- err
	}()

	deadline := time.Now().Add(4 * time.Second)
	var leader, child int
	for {
		if b, err := os.ReadFile(marker); err == nil {
			pids := strings.Fields(string(b))
			if len(pids) != 2 {
				t.Fatalf("invalid PID file: %q", b)
			}
			leader, _ = strconv.Atoi(pids[0])
			child, _ = strconv.Atoi(pids[1])
			if leader <= 0 || child <= 0 {
				t.Fatalf("invalid PID file: %q", b)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("shell did not publish child PID")
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Cleanup(func() {
		// Also clean up if the regression is still present.
		if running(child) {
			_ = syscall.Kill(child, syscall.SIGKILL)
		}
	})
	for running(leader) {
		if time.Now().After(deadline) {
			t.Fatal("shell did not exit")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !running(child) {
		t.Fatal("child was not running at cancellation")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("child kept inherited output pipes open after cancellation")
	}
	if err := syscall.Kill(leader, 0); err != syscall.ESRCH {
		t.Errorf("direct child %d was not reaped: %v", leader, err)
	}
	// Orphaned grandchildren can only be reaped by their new parent; verify
	// actual exit (absent or zombie), not merely successful signal delivery.
	deadline = time.Now().Add(2 * time.Second)
	for running(child) {
		if time.Now().After(deadline) {
			t.Fatalf("same-group descendant %d survived cleanup", child)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCancelReapsDirectChildAfterGroupChange(t *testing.T) {
	if marker := os.Getenv("SHELLBODY_TEST_GROUP_MARKER"); marker != "" {
		group, err := syscall.Getpgid(os.Getppid())
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Setpgid(0, group); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(marker+".tmp", []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(marker+".tmp", marker); err != nil {
			t.Fatal(err)
		}
		time.Sleep(8 * time.Second) // Safety net if cancellation regresses.
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	marker := filepath.Join(t.TempDir(), "pid")
	done := make(chan error, 1)
	go func() {
		_, _, _, err := NewExecutor().Execute(ctx, os.Args[0], []string{"-test.run=^TestCancelReapsDirectChildAfterGroupChange$"}, append(os.Environ(), "SHELLBODY_TEST_GROUP_MARKER="+marker), "", "", 0)
		done <- err
	}()
	var pid int
	deadline := time.Now().Add(4 * time.Second)
	for pid <= 0 {
		if data, err := os.ReadFile(marker); err == nil {
			pid, _ = strconv.Atoi(string(data))
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture never changed groups")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || syscall.Kill(pid, 0) != syscall.ESRCH {
			t.Fatalf("child was not cancelled and reaped: %v", err)
		}
	case <-time.After(2 * time.Second):
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatal("direct child survived cancellation after changing groups")
	}
}

func running(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if os.IsNotExist(err) {
		return false
	}
	_, fields, ok := strings.Cut(string(stat), ") ")
	return err != nil || !ok || len(fields) == 0 || fields[0] != 'Z'
}

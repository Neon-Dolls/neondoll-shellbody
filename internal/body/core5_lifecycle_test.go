package body

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/execution"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/execution/process"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/link/core5"
	"github.com/gorilla/websocket"
)

// Exercise the post-authentication loop over real sockets; the handshake is
// covered by TestExecutionResultSerialization and the recovery test below.
func core5ExecutionSocket(t *testing.T, ctx context.Context) (*Core5Session, *websocket.Conn, <-chan error) {
	t.Helper()
	sess, peer := core5Socket(t)
	done := make(chan error, 1)
	go func() { done <- sess.Serve(ctx) }()
	return sess, peer, done
}

func core5Socket(t *testing.T) (*Core5Session, *websocket.Conn) {
	t.Helper()
	peers := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err == nil {
			peers <- conn
		}
	}))
	t.Cleanup(server.Close)
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := DialCore5("ws"+strings.TrimPrefix(server.URL, "http"), Core5Credentials{CorePublicKey: pub}, execution.NewCore5(process.NewExecutor(), 15*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	var peer *websocket.Conn
	select {
	case peer = <-peers:
	case <-time.After(5 * time.Second):
		t.Fatal("WebSocket upgrade did not complete")
	}
	t.Cleanup(func() { _ = peer.Close() })
	_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	_ = peer.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return sess, peer
}

func core5Request(id, executionID, command string, args ...string) core5.ExecutionRequest {
	return core5.ExecutionRequest{Type: core5.TypeExecutionRequest, ID: id, Payload: core5.ExecutionRequestPayload{
		ExecutionID: executionID, Capability: "process", Operation: "run",
		Arguments: map[string]any{"command": command, "args": args},
	}}
}

func sendCore5Request(t *testing.T, peer *websocket.Conn, req core5.ExecutionRequest) {
	t.Helper()
	if err := peer.WriteJSON(req); err != nil {
		t.Fatal(err)
	}
}

func requireCore5Result(t *testing.T, peer *websocket.Conn, req core5.ExecutionRequest, status core5.ExecutionStatus) core5.ExecutionResult {
	t.Helper()
	var got core5.ExecutionResult
	if err := peer.ReadJSON(&got); err != nil {
		t.Fatal(err)
	}
	if got.Type != core5.TypeExecutionResult || got.CorrelationID != req.ID || got.Payload.ExecutionID != req.Payload.ExecutionID || got.Payload.Status != status {
		t.Fatalf("result for %s/%s (%s): %+v", req.ID, req.Payload.ExecutionID, status, got)
	}
	return got
}

// Publish the process PID atomically, then wait on a FIFO. After release the
// same process prints its result and exits; no sleeps decide completion order.
func gatedCore5Request(t *testing.T, id string) (core5.ExecutionRequest, string, string) {
	t.Helper()
	dir := t.TempDir()
	marker, gate := filepath.Join(dir, "pid"), filepath.Join(dir, "gate")
	if err := syscall.Mkfifo(gate, 0600); err != nil {
		t.Fatal(err)
	}
	return core5Request(id, id, "sh", "-c", `echo "$$" > "$1.tmp"; mv "$1.tmp" "$1"; read -r line < "$2"; printf '%s' "$line"`, "sh", marker, gate), marker, gate
}

func waitCore5PID(t *testing.T, marker string) int {
	t.Helper()
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		data, err := os.ReadFile(marker)
		if err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil || pid <= 0 {
				t.Fatalf("invalid PID marker: %q, %v", data, err)
			}
			return pid
		}
		if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatalf("process never published %s", marker)
		}
	}
}

func releaseCore5Gate(t *testing.T, gate, result string) {
	t.Helper()
	// Wait for the process to open its read end before writing; opening
	// both ends ourselves could discard the data before the reader arrives.
	deadline := time.Now().Add(4 * time.Second)
	var f *os.File
	for {
		var err error
		f, err = os.OpenFile(gate, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.ENXIO) || time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer f.Close()
	if _, err := f.WriteString(result + "\n"); err != nil {
		t.Fatal(err)
	}
}

func TestCore5ConcurrentExecutionOutOfOrder(t *testing.T) {
	_, peer, _ := core5ExecutionSocket(t, context.Background())
	first, firstPID, gate := gatedCore5Request(t, "first")
	sendCore5Request(t, peer, first)
	waitCore5PID(t, firstPID)
	second := core5Request("second", "second", "printf", "%s", "fast")
	sendCore5Request(t, peer, second)
	if got := requireCore5Result(t, peer, second, core5.ExecutionStatusSuccess); got.Payload.Result["stdout"] != "fast" {
		t.Fatalf("unexpected fast result: %+v", got)
	}
	expires := core5Request("expires", "expires", "sleep", "60")
	expires.Payload.Arguments["timeout_s"] = 0.1
	requireExitCode := func(req core5.ExecutionRequest, status core5.ExecutionStatus, code float64) {
		sendCore5Request(t, peer, req)
		if got := requireCore5Result(t, peer, req, status); got.Payload.Result["exit_code"] != code {
			t.Fatalf("unexpected exit code: %+v", got)
		}
	}
	requireExitCode(expires, core5.ExecutionStatusExpired, -1)
	requireExitCode(core5Request("failed", "failed", "sh", "-c", "exit 42"), core5.ExecutionStatusFailed, 42)
	requireExitCode(core5Request("missing", "missing", filepath.Join(t.TempDir(), "not-an-executable")), core5.ExecutionStatusFailed, -1)
	releaseCore5Gate(t, gate, "slow")
	if got := requireCore5Result(t, peer, first, core5.ExecutionStatusSuccess); got.Payload.Result["stdout"] != "slow" {
		t.Fatalf("unexpected slow result: %+v", got)
	}
}

func TestCore5DuplicateInFlightExecution(t *testing.T) {
	_, peer, _ := core5ExecutionSocket(t, context.Background())
	first, firstPID, gate := gatedCore5Request(t, "original")
	sendCore5Request(t, peer, first)
	waitCore5PID(t, firstPID)
	marker := filepath.Join(t.TempDir(), "duplicate-started")
	duplicate := core5Request("duplicate", first.Payload.ExecutionID, "touch", marker)
	// An exact retry has the original correlation ID and must not
	// produce a second result. A distinct request must get a rejection.
	sendCore5Request(t, peer, first)
	sendCore5Request(t, peer, duplicate)
	got := requireCore5Result(t, peer, duplicate, core5.ExecutionStatusFailed)
	if got.Payload.Result["error"] != "execution ID is already in progress" {
		t.Fatalf("unexpected duplicate result: %+v", got)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("duplicate command ran or marker check failed: %v", err)
	}
	releaseCore5Gate(t, gate, "original")
	requireCore5Result(t, peer, first, core5.ExecutionStatusSuccess)
}

func TestCore5ShutdownReapsAllWorkers(t *testing.T) {
	_, peer, done := core5ExecutionSocket(t, context.Background())
	var pids []int
	for _, id := range []string{"first", "second"} {
		req, marker, _ := gatedCore5Request(t, id)
		sendCore5Request(t, peer, req)
		pids = append(pids, waitCore5PID(t, marker))
	}
	_ = peer.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not join execution workers")
	}
	for _, pid := range pids {
		if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
			t.Errorf("process %d still exists after Serve returned (alive or unreaped): %v", pid, err)
		}
	}
}

func TestCore5ShutdownInterruptsIdleRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, peer, done := core5ExecutionSocket(t, ctx)
	req := core5Request("ready", "ready", "true")
	sendCore5Request(t, peer, req)
	requireCore5Result(t, peer, req, core5.ExecutionStatusSuccess)
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("Serve returned %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("idle read blocked Serve shutdown")
	}
}

func TestCore5ShutdownInterruptsBlockedWrite(t *testing.T) {
	t.Run("local-close", func(t *testing.T) { testCore5BlockedWrite(t, false) })
	t.Run("peer-disconnect", func(t *testing.T) { testCore5BlockedWrite(t, true) })
}

func testCore5BlockedWrite(t *testing.T, disconnect bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess, peer, done := core5ExecutionSocket(t, ctx)
	// Keep the real TCP connection backpressured: peer will not read, and
	// the payload is much larger than the send and receive buffers.
	if err := sess.conn.UnderlyingConn().(*net.TCPConn).SetWriteBuffer(4096); err != nil {
		t.Fatal(err)
	}
	if err := peer.UnderlyingConn().(*net.TCPConn).SetReadBuffer(4096); err != nil {
		t.Fatal(err)
	}
	active, marker, _ := gatedCore5Request(t, "active")
	sendCore5Request(t, peer, active)
	pid := waitCore5PID(t, marker)
	sendCore5Request(t, peer, core5Request("large", "large", "sh", "-c", "yes x | head -c 2097152"))
	deadline := time.Now().Add(4 * time.Second)
	for sess.writeMu.TryLock() {
		sess.writeMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("result writer did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if disconnect {
		sendCore5Request(t, peer, core5Request("duplicate", active.Payload.ExecutionID, "false"))
		// The second live process proves the reader dispatched the duplicate
		// despite another result writer holding the socket's write lock.
		other, otherMarker, _ := gatedCore5Request(t, "other")
		sendCore5Request(t, peer, other)
		otherPID := waitCore5PID(t, otherMarker)
		_ = peer.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("peer disconnect did not unblock result writers")
		}
		for _, p := range []int{pid, otherPID} {
			if err := syscall.Kill(p, 0); err != syscall.ESRCH {
				t.Fatalf("process %d survived peer disconnect: %v", p, err)
			}
		}
		return
	}
	// Exercise both stop paths concurrently; neither may have to obtain the
	// write lock in order to close the transport that holds it.
	var closes sync.WaitGroup
	for range 2 {
		closes.Go(func() {
			if err := sess.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked write prevented Serve from joining workers")
	}
	closes.Wait()
	if len(sess.inFlightExec) != 0 {
		t.Fatal("session retained an execution after Close")
	}
}

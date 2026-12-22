//go:build linux && integration

package combined

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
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

	_ "modernc.org/sqlite"
)

const (
	beforeLine      = "combined acceptance: first terminal turn"
	beforeReply     = "combined acceptance reply: first"
	interruptedLine = "combined acceptance: gated terminal turn"
	afterLine       = "combined acceptance: resumed terminal turn"
	afterReply      = "combined acceptance reply: resumed"
	interruptedID   = "combined-interrupted"
)

type scenario struct {
	core, shell                 *process
	terminal                    *os.File
	proxy                       *wsRelay
	model                       *modelFixture
	guard, db, dir, bodyID, sid string
	auth                        frame
}

func (s scenario) run(t *testing.T) {
	t.Helper()
	initial := s.sendLine(t, s.auth.socket, beforeLine)
	s.assertReply(t, initial, beforeReply)
	chat := s.sendLine(t, s.auth.socket, interruptedLine)
	select {
	case <-s.model.entered:
	case <-time.After(checkpointTimeout):
		t.Fatal("Core cognition did not enter gated model request")
	}

	// The model cannot reply until released. Core must still dispatch an
	// authorized execution on the same socket and Body must start its child.
	marker := filepath.Join(s.dir, "interrupted.starts")
	result := s.startGuard(t, interruptedID, map[string]any{
		"command": "/bin/sh", "args": []string{"-c", `printf '%s\n' "$$" >> "$1" || exit 1; exec /bin/sleep 60`, "fixture", marker}, "timeout_s": 45,
	})
	s.executionRequest(t, s.auth.socket, interruptedID)
	pid := s.awaitChild(t, marker, result)
	// A second fixed execution round-trips with both chat and the long child pending.
	s.assertFixtureSuccess(t, s.auth.socket, "combined-concurrent")
	assertDirectChild(t, pid, s.shell.cmd.Process.Pid)
	if n := s.proxy.count(func(f frame) bool { return f.socket == chat.socket && f.fromCore && f.CorrelationID == chat.ID }); n != 0 {
		t.Fatalf("gated chat got %d responses before release", n)
	}
	s.model.release()
	s.assertReply(t, chat, "concurrent-model-turn")
	assertDirectChild(t, pid, s.shell.cmd.Process.Pid)
	s.proxy.cut(t, s.auth.socket)
	failed := awaitGuard(t, result)
	if failed.ExecutionID != interruptedID || failed.Status != "failed" || !strings.Contains(failed.Error, "Doll Link session disconnected") {
		t.Fatalf("expected correlated Guard disconnect failure for %s, got %+v", interruptedID, failed)
	}
	await(t, "interrupted direct child reaped (ESRCH, not zombie)", func() bool {
		s.shell.assertRunning(t)
		return syscall.Kill(pid, 0) == syscall.ESRCH
	})
	t.Logf("Guard returned %s for %s on socket cut; direct child %d reaped", failed.Status, failed.ExecutionID, pid)
	s.core.assertRunning(t)

	// Do not restart, re-enroll, or initiate another transport externally.
	// The replacement must authenticate while stdin is idle.
	resume := s.proxy.awaitFrame(t, "new authenticated connection", func(f frame) bool {
		return f.socket != s.auth.socket && f.fromCore && f.Type == "body.auth.accept"
	})
	if resume.BodyID != s.bodyID || resume.SessionID == "" || resume.SessionID == s.auth.SessionID {
		t.Fatalf("wrong reauthentication: Body=%q transport=%q, previous=%q", resume.BodyID, resume.SessionID, s.auth.SessionID)
	}
	s.proxy.awaitFrame(t, "capabilities re-advertised on new authenticated socket", func(f frame) bool {
		return f.socket == resume.socket && !f.fromCore && f.Type == "body.capabilities" && f.BodyID == s.bodyID
	})
	selected := s.proxy.awaitFrame(t, "session.select on new authenticated socket", func(f frame) bool {
		return f.socket == resume.socket && !f.fromCore && f.Type == "session.select"
	})
	var selector struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal(selected.Payload, &selector) != nil || selector.SessionID != s.sid || acceptedSession(t, s.proxy, selected, "active") != s.sid {
		t.Fatalf("did not resume durable SID %s: select payload %s", s.sid, selected.Payload)
	}
	s.assertReply(t, s.sendLine(t, resume.socket, afterLine), afterReply)
	s.assertFixtureSuccess(t, resume.socket, "combined-fresh")
	assertDurableSession(t, s.db, s.bodyID, s.sid, "active")

	// A replay could start a process without ever returning a result. Check
	// both an append-only start marker and dispatches across both sockets.
	observeUntil := time.Now().Add(500 * time.Millisecond)
	await(t, "no replay after reauthentication and fresh success", func() bool {
		s.core.assertRunning(t)
		s.shell.assertRunning(t)
		if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
			t.Fatalf("interrupted fixture PID %d still exists: %v", pid, err)
		}
		if b, err := os.ReadFile(marker); err != nil || string(b) != fmt.Sprintf("%d\n", pid) {
			t.Fatalf("interrupted fixture did not start exactly once: %q (%v)", b, err)
		}
		if n := s.proxy.count(func(f frame) bool {
			return f.fromCore && f.Type == "execution.request" && executionID(f) == interruptedID
		}); n != 1 {
			t.Fatalf("interrupted execution dispatched %d times, want 1", n)
		}
		if n := s.proxy.count(func(f frame) bool { return !f.fromCore && f.Type == "session.create" }); n != 1 {
			t.Fatalf("conversation created %d times, want 1", n)
		}
		if n := s.proxy.count(func(f frame) bool {
			return !f.fromCore && f.Type == "interaction" && eventText(f.Event) == interruptedLine
		}); n != 1 {
			t.Fatalf("concurrent chat sent %d times, want 1", n)
		}
		if n := s.proxy.socketCount(); n != 2 {
			t.Fatalf("opened %d WebSocket connections, want initial and recovered only", n)
		}
		return !time.Now().Before(observeUntil)
	})
	t.Logf("same Shell Body PID %d reauthenticated as %s on %s and resumed %s; fresh reply and execution passed; no replay observed", s.shell.cmd.Process.Pid, s.bodyID, resume.SessionID, s.sid)
	if err := s.terminal.Close(); err != nil {
		t.Fatal(err)
	}
	closing := s.proxy.awaitFrame(t, "terminal session.close on EOF", func(f frame) bool {
		return !f.fromCore && f.socket == resume.socket && f.Type == "session.close"
	})
	if acceptedSession(t, s.proxy, closing, "closed") != s.sid {
		t.Fatal("EOF closed the wrong conversation SID")
	}
	select {
	case <-s.shell.done:
		if s.shell.err != nil {
			t.Fatalf("Shell Body EOF exit: %v", s.shell.err)
		}
	case <-time.After(checkpointTimeout):
		t.Fatal("Shell Body did not exit on EOF")
	}
	assertDurableSession(t, s.db, s.bodyID, s.sid, "closed")
}

func acceptedSession(t *testing.T, proxy *wsRelay, request frame, status string) string {
	t.Helper()
	response := proxy.awaitFrame(t, "correlated Core response to "+request.Type, func(f frame) bool {
		return f.fromCore && f.socket == request.socket && f.Type == "session.result" && f.CorrelationID == request.ID
	})
	var p struct {
		Status    string `json:"status"`
		Operation string `json:"operation"`
		Session   struct {
			ID     string `json:"session_id"`
			Status string `json:"status"`
		} `json:"session"`
	}
	if json.Unmarshal(response.Payload, &p) != nil || p.Status != "ok" || p.Operation != request.Type || p.Session.ID == "" || p.Session.Status != status {
		t.Fatalf("%s was not accepted with session status %s: %s", request.Type, status, response.Payload)
	}
	return p.Session.ID
}

func assertDurableSession(t *testing.T, path, bodyID, sid, status string) {
	t.Helper()
	assertDurableSessionCount(t, path, bodyID, sid, status, 1)
}

func assertDurableSessionCount(t *testing.T, path, bodyID, sid, status string, count int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM interaction_sessions`).Scan(&n); err != nil || n != count {
		t.Fatalf("expected %d durable conversations, got %d (%v)", count, n, err)
	}
	var ownerKind, owner, got string
	if err := db.QueryRow(`SELECT owner_kind, owner_instance_id, status FROM interaction_sessions WHERE session_id = ?`, sid).Scan(&ownerKind, &owner, &got); err != nil || ownerKind != "body" || owner != bodyID || got != status {
		t.Fatalf("durable SID %s: got %s/%s status %q, want body/%s status %q (query: %v)", sid, ownerKind, owner, got, bodyID, status, err)
	}
}

func sendLine(t *testing.T, terminal *os.File, text string) {
	t.Helper()
	if err := terminal.SetWriteDeadline(time.Now().Add(checkpointTimeout)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(terminal, text); err != nil {
		t.Fatal(err)
	}
}

func (s scenario) sendLine(t *testing.T, socket int, text string) frame {
	t.Helper()
	sendLine(t, s.terminal, text)
	return s.awaitLine(t, socket, text)
}

func (s scenario) awaitLine(t *testing.T, socket int, text string) frame {
	t.Helper()
	f := s.proxy.awaitFrame(t, "terminal interaction: "+text, func(f frame) bool {
		return !f.fromCore && f.socket == socket && f.Type == "interaction" && eventText(f.Event) == text
	})
	var e frame
	if json.Unmarshal(f.Event, &e) != nil || e.ID == "" || f.SessionID != s.sid {
		t.Fatalf("interaction did not use durable SID %s: %+v", s.sid, f)
	}
	f.ID = e.ID
	return f
}

func (s scenario) assertReply(t *testing.T, chat frame, want string) {
	t.Helper()
	f := s.proxy.awaitFrame(t, "correlated Doll reply", func(f frame) bool {
		return f.fromCore && f.socket == chat.socket && f.CorrelationID == chat.ID
	})
	if f.Type != "message" || payloadText(f.Payload) != want {
		t.Fatalf("wrong correlated Doll reply: type=%s, payload=%s", f.Type, f.Payload)
	}
	await(t, "reply displayed to the terminal: "+want, func() bool { return strings.Contains(s.shell.log(), want) })
}

func eventText(raw json.RawMessage) string {
	var f frame
	_ = json.Unmarshal(raw, &f)
	return payloadText(f.Payload)
}

func payloadText(raw json.RawMessage) string {
	var p struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &p)
	return p.Text
}

type modelFixture struct {
	server                 *httptest.Server
	entered, released      chan struct{}
	startOnce, releaseOnce sync.Once
}

func newModel(t *testing.T) *modelFixture {
	m := &modelFixture{entered: make(chan struct{}), released: make(chan struct{})}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&request); err != nil {
			http.Error(w, "invalid model request", http.StatusBadRequest)
			return
		}
		var text string
		for _, msg := range request.Messages {
			if msg.Role == "user" {
				_ = json.Unmarshal(msg.Content, &text)
			}
		}
		var reply string
		switch text {
		case beforeLine:
			reply = beforeReply
		case afterLine:
			reply = afterReply
		case interruptedLine:
			m.startOnce.Do(func() { close(m.entered) })
			select {
			case <-r.Context().Done():
				return
			case <-m.released:
			}
			reply = "concurrent-model-turn"
		default:
			http.Error(w, "unexpected model input", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": reply}}}})
	}))
	t.Cleanup(func() { m.release(); m.server.Close() })
	return m
}

func (m *modelFixture) release() { m.releaseOnce.Do(func() { close(m.released) }) }

type guardResult struct {
	ExecutionID string `json:"execution_id"`
	Status      string `json:"status"`
	Error       string `json:"error"`
	Output      string `json:"output"`
}

type guardCall struct {
	result guardResult
	err    error
}

func (s scenario) startGuard(t *testing.T, id string, args map[string]any) <-chan guardCall {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"execution_id": id, "doll": "core4-acceptance", "body": s.bodyID, "capability": "process", "operation": "run", "arguments": args,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*checkpointTimeout)
	t.Cleanup(cancel)
	done := make(chan guardCall, 1)
	go func() {
		dial := (&net.Dialer{}).DialContext
		transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx, "unix", s.guard) }}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/execute", bytes.NewReader(payload))
		if err != nil {
			done <- guardCall{err: err}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			done <- guardCall{err: err}
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			done <- guardCall{err: fmt.Errorf("local Guard status %s", resp.Status)}
			return
		}
		var result guardResult
		err = json.NewDecoder(resp.Body).Decode(&result)
		done <- guardCall{result: result, err: err}
	}()
	return done
}

func awaitGuard(t *testing.T, done <-chan guardCall) guardResult {
	t.Helper()
	select {
	case call := <-done:
		if call.err != nil {
			t.Fatal(call.err)
		}
		return call.result
	case <-time.After(checkpointTimeout):
		t.Fatal("timed out waiting for Core Guard execution result")
		return guardResult{}
	}
}

func executionID(f frame) string {
	var p struct {
		ExecutionID string `json:"execution_id"`
	}
	_ = json.Unmarshal(f.Payload, &p)
	return p.ExecutionID
}

func (s scenario) executionRequest(t *testing.T, socket int, execution string) frame {
	t.Helper()
	request := s.proxy.awaitFrame(t, "Core Guard dispatch "+execution, func(f frame) bool {
		return f.fromCore && f.socket == socket && f.Type == "execution.request" && executionID(f) == execution
	})
	if request.ID == "" || request.BodyID != s.bodyID {
		t.Fatalf("malformed Guard dispatch: %+v", request)
	}
	return request
}

func (s scenario) assertFixtureSuccess(t *testing.T, socket int, id string) {
	t.Helper()
	done := s.startGuard(t, id, map[string]any{"command": "/usr/bin/printf", "args": []string{"%s", id}})
	result := awaitGuard(t, done)
	var out struct {
		Stdout   string `json:"stdout"`
		ExitCode *int   `json:"exit_code"`
	}
	if result.ExecutionID != id || result.Status != "success" || json.Unmarshal([]byte(result.Output), &out) != nil || out.Stdout != id || out.ExitCode == nil || *out.ExitCode != 0 {
		t.Fatalf("expected correlated Guard success with stdout %q, got %+v", id, result)
	}
	request := s.executionRequest(t, socket, id)
	s.proxy.awaitFrame(t, "correlated execution.result on shared socket: "+id, func(f frame) bool {
		return !f.fromCore && f.socket == socket && f.Type == "execution.result" && f.CorrelationID == request.ID && f.BodyID == s.bodyID && executionID(f) == id
	})
}

func (s scenario) awaitChild(t *testing.T, marker string, done <-chan guardCall) (pid int) {
	t.Helper()
	await(t, "authorized interrupted fixture's child PID", func() bool {
		select {
		case call := <-done:
			t.Fatalf("Guard returned before fixture started: %+v", call)
		default:
		}
		b, err := os.ReadFile(marker)
		if os.IsNotExist(err) || (err == nil && len(b) == 0) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		pid, err = strconv.Atoi(strings.TrimSuffix(string(b), "\n"))
		if err != nil || pid <= 1 || !strings.HasSuffix(string(b), "\n") {
			t.Fatalf("invalid fixture PID marker %q", b)
		}
		assertDirectChild(t, pid, s.shell.cmd.Process.Pid)
		return true
	})
	return pid
}

func assertDirectChild(t *testing.T, pid, parent int) {
	t.Helper()
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatalf("expected live fixture PID %d: %v", pid, err)
	}
	found := false
	for _, line := range strings.Split(string(status), "\n") {
		if strings.HasPrefix(line, "State:") && strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(line, "State:")), "Z") {
			t.Fatalf("fixture PID %d zombie before cut", pid)
		}
		if strings.HasPrefix(line, "PPid:") && strings.TrimSpace(strings.TrimPrefix(line, "PPid:")) == strconv.Itoa(parent) {
			found = true
		}
	}
	if !found {
		t.Fatalf("fixture PID %d is not a direct child of Shell Body PID %d", pid, parent)
	}
}

func (p *wsRelay) count(match func(frame) bool) (count int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, f := range p.frames {
		if match(f) {
			count++
		}
	}
	return
}

func (p *wsRelay) socketCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sockets)
}

func (p *wsRelay) cut(t *testing.T, socket int) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if socket < 0 || socket != len(p.sockets)-1 {
		t.Fatalf("expected to cut the latest WebSocket; opened %d (target %d)", len(p.sockets), socket)
	}
	p.sockets[socket].close()
}

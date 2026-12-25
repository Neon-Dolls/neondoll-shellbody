//go:build linux && integration

package combined

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestDaemonChatAcrossProcessRestart(t *testing.T) {
	bin := binary(t, "NEONDOLL_SHELLBODY")
	verifyPinnedCore(t)
	for _, tc := range []struct {
		name   string
		refuse bool
	}{
		{"resume", false}, {"refusal_then_replacement", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, state := enrollFixture(t, bin, "restart")
			socket := filepath.Join(s.dir, "chat.sock")
			start := func(generation int) {
				previous := -1
				if s.shell != nil {
					previous = s.auth.socket
				}
				cmd := exec.Command(bin, "daemon", "--state-dir", state, "--core-url", s.proxy.url())
				cmd.Env = append(cmd.Environ(), "NEONDOLL_SHELLBODY_SOCKET="+socket)
				s.shell = startProcess(t, filepath.Join(s.dir, fmt.Sprintf("daemon-%d.log", generation)), nil, cmd)
				await(t, "daemon socket", func() bool { s.shell.assertRunning(t); return isUnixSocket(socket) })
				previousAuth := s.auth.SessionID
				s.auth = awaitAuth(t, s, previous)
				if s.auth.SessionID == previousAuth {
					t.Fatalf("reused authentication session %q", previousAuth)
				}
			}
			stop := func() {
				if err := s.shell.cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				if err := awaitAttachmentExit(t, s.shell, "daemon SIGTERM"); err != nil {
					t.Fatalf("daemon shutdown: %v", err)
				}
				if _, err := os.Lstat(socket); !os.IsNotExist(err) {
					t.Fatalf("daemon socket remains after shutdown: %v", err)
				}
				s.core.assertRunning(t)
			}
			attach := func(label string) scenario {
				client, input := startDaemonAttachment(t, s.dir, bin, socket, label)
				terminal := s
				terminal.shell, terminal.terminal = client, input
				return terminal
			}
			count := func(kind string) int {
				return s.proxy.count(func(f frame) bool { return !f.fromCore && f.Type == kind })
			}
			selectSaved := func() frame {
				req := s.proxy.awaitFrame(t, "startup selection of saved SID", func(f frame) bool {
					return !f.fromCore && f.socket == s.auth.socket && f.Type == "session.select"
				})
				var payload struct {
					SessionID string `json:"session_id"`
				}
				if err := json.Unmarshal(req.Payload, &payload); err != nil || payload.SessionID != s.sid {
					t.Fatalf("startup select payload %s, want %q: %v", req.Payload, s.sid, err)
				}
				return req
			}

			start(1)
			terminal := attach("initial")
			create := s.proxy.awaitFrame(t, "original create", func(f frame) bool {
				return !f.fromCore && f.socket == s.auth.socket && f.Type == "session.create"
			})
			s.sid = acceptedSession(t, s.proxy, create, "active")
			terminal.sid = s.sid
			terminal.assertReply(t, terminal.sendLine(t, s.auth.socket, beforeLine), beforeReply)
			assertAttachmentIdentity(t, terminal.shell, s)
			oldSID, firstPID := s.sid, s.shell.cmd.Process.Pid
			stop()
			if err := awaitAttachmentExit(t, terminal.shell, "daemon stopped"); err != nil {
				t.Fatal(err)
			}
			if tc.refuse {
				// Modify only the isolated fixture DB. The relay does not forge the refusal.
				closeFixtureSession(t, s.db, oldSID)
			}
			start(2)
			secondPID := s.shell.cmd.Process.Pid
			if secondPID == firstPID {
				t.Fatalf("daemon PID did not change: %d", firstPID)
			}
			selection := selectSaved() // Must occur before any CLI attaches.
			if !tc.refuse {
				if got := acceptedSession(t, s.proxy, selection, "active"); got != oldSID {
					t.Fatalf("resumed %q, want %q", got, oldSID)
				}
				terminal = attach("resumed")
				terminal.assertReply(t, terminal.sendLine(t, s.auth.socket, afterLine), afterReply)
				assertAttachmentIdentity(t, terminal.shell, s)
				assertDaemonConversation(t, s, 2)
				assertDurableSessionCount(t, s.db, s.bodyID, oldSID, "active", 1)
				t.Logf("daemon PID %d → %d; Body %s resumed %s on fresh auth %s with one total create", firstPID, secondPID, s.bodyID, oldSID, s.auth.SessionID)
				return
			}

			assertSelectRefused(t, s, selection)
			terminal = attach("blocked")
			await(t, "plain CLI stays attached and offers /new", func() bool {
				terminal.shell.assertRunning(t)
				log := terminal.shell.log()
				return strings.Contains(log, "cannot resume conversation") && strings.Contains(log, "type /new")
			})
			if n := count("session.create"); n != 1 {
				t.Fatalf("created a replacement without /new: %d creates", n)
			}
			finish, assertOnce := startBlockedFixture(t, s)
			sendLine(t, terminal.terminal, "/new")
			create = s.proxy.awaitFrame(t, "explicit create on the same authenticated socket", func(f frame) bool {
				return !f.fromCore && f.socket == s.auth.socket && f.Type == "session.create"
			})
			s.sid = acceptedSession(t, s.proxy, create, "active")
			if s.sid == oldSID {
				t.Fatalf("/new returned refused SID %q", oldSID)
			}
			terminal.sid = s.sid
			terminal.assertReply(t, terminal.sendLine(t, s.auth.socket, afterLine), afterReply)
			assertAttachmentIdentity(t, terminal.shell, s)
			finish()
			assertOnce()
			if n := s.proxy.socketCount(); n != 2 {
				t.Fatalf("/new changed authenticated connection: %d sockets", n)
			}
			stop()
			if err := awaitAttachmentExit(t, terminal.shell, "replacement daemon stopped"); err != nil {
				t.Fatal(err)
			}
			start(3)
			if s.shell.cmd.Process.Pid == secondPID {
				t.Fatal("third daemon did not get a new PID")
			}
			if got := acceptedSession(t, s.proxy, selectSaved(), "active"); got != s.sid {
				t.Fatalf("selected %q after second restart, want replacement %q", got, s.sid)
			}
			terminal = attach("replacement-resumed")
			terminal.assertReply(t, terminal.sendLine(t, s.auth.socket, beforeLine), beforeReply)
			assertAttachmentIdentity(t, terminal.shell, s)
			assertOnce()
			assertDurableSessionCount(t, s.db, s.bodyID, oldSID, "closed", 2)
			assertDurableSessionCount(t, s.db, s.bodyID, s.sid, "active", 2)
			if creates, closes, sockets := count("session.create"), count("session.close"), s.proxy.socketCount(); creates != 2 || closes != 0 || sockets != 3 {
				t.Fatalf("got %d creates, %d closes, %d sockets; want 2, 0, 3", creates, closes, sockets)
			}
			t.Logf("Body %s: Core refused %s after restart; /new and in-flight execution shared one authenticated socket; %s resumed across second restart", s.bodyID, oldSID, s.sid)
		})
	}
}

func assertSelectRefused(t *testing.T, s scenario, req frame) {
	t.Helper()
	refusal := s.proxy.awaitFrame(t, "Core refusal for closed SID", func(f frame) bool {
		return f.fromCore && f.socket == req.socket && f.Type == "session.result" && f.CorrelationID == req.ID
	})
	var payload struct {
		Status string `json:"status"`
		Error  struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(refusal.Payload, &payload); err != nil || payload.Status != "error" || payload.Error.Code != "session_unavailable" {
		t.Fatalf("unexpected selection refusal: %s (%v)", refusal.Payload, err)
	}
}

func startBlockedFixture(t *testing.T, s scenario) (finish, assertOnce func()) {
	t.Helper()
	const id = "restart-blocked-overlap"
	marker, gate := filepath.Join(s.dir, "started"), filepath.Join(s.dir, "release")
	done := s.startGuard(t, id, map[string]any{
		"command": "/bin/sh", "args": []string{"-c", `printf '%s\n' "$$" >> "$1"; while [ ! -f "$2" ]; do sleep 0.05; done; printf '%s' "$3"`, "fixture", marker, gate, id},
	})
	req := s.executionRequest(t, s.auth.socket, id)
	pid := s.awaitChild(t, marker, done)
	finish = func() {
		assertDirectChild(t, pid, s.shell.cmd.Process.Pid)
		if err := os.WriteFile(gate, nil, 0600); err != nil {
			t.Fatal(err)
		}
		result := awaitGuard(t, done)
		var out struct {
			Stdout   string `json:"stdout"`
			ExitCode *int   `json:"exit_code"`
		}
		if result.ExecutionID != id || result.Status != "success" || json.Unmarshal([]byte(result.Output), &out) != nil || out.Stdout != id || out.ExitCode == nil || *out.ExitCode != 0 {
			t.Fatalf("in-flight fixture did not finish successfully: %+v", result)
		}
		s.proxy.awaitFrame(t, "fixture result on original socket", func(f frame) bool {
			return !f.fromCore && f.socket == req.socket && f.Type == "execution.result" && f.CorrelationID == req.ID && executionID(f) == id && f.BodyID == s.bodyID
		})
	}
	assertOnce = func() {
		t.Helper()
		data, err := os.ReadFile(marker)
		if err != nil || string(data) != fmt.Sprintf("%d\n", pid) {
			t.Fatalf("fixture ran more than once or lost marker: %q (%v)", data, err)
		}
		if n := s.proxy.count(func(f frame) bool { return f.fromCore && f.Type == "execution.request" && executionID(f) == id }); n != 1 {
			t.Fatalf("fixture dispatched %d times, want once", n)
		}
		if n := s.proxy.count(func(f frame) bool { return !f.fromCore && f.Type == "execution.result" && executionID(f) == id }); n != 1 {
			t.Fatalf("fixture returned %d results, want once", n)
		}
		if n := s.proxy.count(func(f frame) bool { return f.fromCore && f.Type == "execution.cancel" && executionID(f) == id }); n != 0 {
			t.Fatalf("fixture was canceled %d times", n)
		}
	}
	return finish, assertOnce
}

//go:build linux && integration

package combined

import (
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func recoverRefusedDaemonChat(t *testing.T, s *scenario, bin, socket string, prior *process, input *os.File, priorAuth frame) (*process, *os.File, frame) {
	t.Helper()
	pid, oldSID := s.shell.cmd.Process.Pid, s.sid
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := awaitAttachmentExit(t, prior, "detach before refused resume"); err != nil {
		t.Fatal(err)
	}
	// Close the saved session out of band in this isolated fixture DB. No
	// injected WebSocket frames: the pinned Core must itself refuse selection.
	closeFixtureSession(t, s.db, oldSID)
	s.proxy.cut(t, priorAuth.socket)
	auth := awaitAuth(t, *s, priorAuth.socket)
	if auth.SessionID == priorAuth.SessionID {
		t.Fatalf("Core did not replace the cut transport: %s", auth.SessionID)
	}
	selectReq := s.proxy.awaitFrame(t, "selection of the closed SID", func(f frame) bool {
		return f.socket == auth.socket && !f.fromCore && f.Type == "session.select"
	})
	var selection struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(selectReq.Payload, &selection); err != nil || selection.SessionID != oldSID {
		t.Fatalf("wrong select request: %s (%v)", selectReq.Payload, err)
	}
	refusal := s.proxy.awaitFrame(t, "real Core refusal to select closed SID", func(f frame) bool {
		return f.socket == auth.socket && f.fromCore && f.Type == "session.result" && f.CorrelationID == selectReq.ID
	})
	var result struct {
		Status string `json:"status"`
		Error  struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(refusal.Payload, &result); err != nil || result.Status != "error" || result.Error.Code != "session_unavailable" {
		t.Fatalf("wrong select result: %s (%v)", refusal.Payload, err)
	}

	client, input := startDaemonAttachment(t, s.dir, bin, socket, "reattach-refused")
	await(t, "plain client displays the refusal and /new hint", func() bool {
		client.assertRunning(t)
		log := client.log()
		return strings.Contains(log, "cannot resume conversation") && strings.Contains(log, "/new")
	})
	assertDurableSession(t, s.db, s.bodyID, oldSID, "closed")
	s.assertFixtureSuccess(t, auth.socket, "daemon-chat-blocked")
	sendLine(t, input, "/new")
	created := s.proxy.awaitFrame(t, "explicit replacement on the existing authenticated WebSocket", func(f frame) bool {
		return f.socket == auth.socket && !f.fromCore && f.Type == "session.create"
	})
	s.sid = acceptedSession(t, s.proxy, created, "active")
	if s.sid == oldSID {
		t.Fatalf("/new reused the refused SID %q", oldSID)
	}
	await(t, "plain client displays the replacement identity", func() bool {
		return strings.Contains(client.log(), "attached (body_id="+s.bodyID+" session="+s.sid+")")
	})
	terminal := *s
	terminal.shell, terminal.terminal = client, input
	// A second /new must not rotate a healthy conversation or get sent as chat.
	sendLine(t, input, "/new")
	terminal.assertReply(t, terminal.sendLine(t, auth.socket, afterLine), afterReply)
	s.assertFixtureSuccess(t, auth.socket, "daemon-chat-unblocked")
	assertDurableSessionCount(t, s.db, s.bodyID, oldSID, "closed", 2)
	assertDurableSessionCount(t, s.db, s.bodyID, s.sid, "active", 2)
	s.shell.assertRunning(t)
	if sockets, pidNow := s.proxy.socketCount(), s.shell.cmd.Process.Pid; sockets != 3 || pidNow != pid {
		t.Fatalf("recovery replaced transport or daemon: %d sockets, PID %d (was %d)", sockets, pidNow, pid)
	}
	if n := s.proxy.count(func(f frame) bool { return !f.fromCore && f.Type == "session.create" }); n != 2 {
		t.Fatalf("got %d creates including the original; want 2", n)
	}
	if n := s.proxy.count(func(f frame) bool { return f.socket == auth.socket && !f.fromCore && f.Type == "interaction" }); n != 1 {
		t.Fatalf("got %d chat requests on recovery transport; want only the new message", n)
	}
	t.Logf("Core refused SID %s; explicit /new opened %s on transport %s; same daemon PID %d and Body %s executed before and after /new", oldSID, s.sid, auth.SessionID, pid, s.bodyID)
	return client, input, auth
}

func closeFixtureSession(t *testing.T, path, sid string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw&_pragma=busy_timeout(2000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	result, err := db.Exec(`UPDATE interaction_sessions SET status = 'closed' WHERE session_id = ? AND status = 'active'`, sid)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("fixture close changed %d rows, want 1: %v", n, err)
	}
}

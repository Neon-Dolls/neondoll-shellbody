//go:build linux && integration

package combined

import (
	"debug/buildinfo"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const daemonCoreRevision = "5825d34a33c7756e7a8c8361effc6977d9469419"

func TestDaemonLocalChatDetachesAndResumes(t *testing.T) {
	bodyBin := binary(t, "NEONDOLL_SHELLBODY")
	verifyPinnedCore(t)
	s, state := enrollFixture(t, bodyBin, "daemon")
	socket := filepath.Join(s.dir, "chat.sock")
	cmd := exec.Command(bodyBin, "daemon", "--state-dir", state, "--core-url", s.proxy.url())
	cmd.Env = append(cmd.Environ(), "NEONDOLL_SHELLBODY_SOCKET="+socket)
	s.shell = startProcess(t, filepath.Join(s.dir, "daemon.log"), nil, cmd)
	await(t, "foreground daemon listening on Unix socket", func() bool {
		s.shell.assertRunning(t)
		return isUnixSocket(socket)
	})
	s.auth = awaitAuth(t, s, -1)

	pid := s.shell.cmd.Process.Pid
	holdingOld := make(chan struct{})
	oldPath, releaseOld := daemonTestUnixRelay(t, socket, filepath.Join(s.dir, "old.sock"), daemonRelayOptions{holding: holdingOld})
	first, input := startDaemonAttachment(t, s.dir, bodyBin, oldPath, "first")
	sendLine(t, input, beforeLine)
	create := s.proxy.awaitFrame(t, "initial conversation on daemon WebSocket", func(f frame) bool {
		return f.socket == s.auth.socket && !f.fromCore && f.Type == "session.create"
	})
	s.sid = acceptedSession(t, s.proxy, create, "active")
	firstChat := s.awaitLine(t, s.auth.socket, beforeLine)
	terminal := s
	terminal.shell = first
	terminal.assertReply(t, firstChat, beforeReply)
	assertAttachmentIdentity(t, first, s)

	// A truly concurrent CLI cannot take ownership or send a chat message.
	contender, contenderInput := startDaemonAttachment(t, s.dir, bodyBin, socket, "contender-while-owned")
	sendLine(t, contenderInput, "must not reach Core")
	if err := awaitAttachmentExit(t, contender, "exclusive attachment refusal"); err != nil ||
		!strings.Contains(contender.log(), "another terminal is attached") {
		t.Fatalf("live owner was not preserved: %v; %s", err, contender.log())
	}
	if n := s.proxy.count(func(f frame) bool { return f.socket == s.auth.socket && !f.fromCore && f.Type == "interaction" }); n != 1 {
		t.Fatalf("Core saw %d chat requests, want only the original CLI's request", n)
	}

	nextPath, _ := daemonTestUnixRelay(t, socket, filepath.Join(s.dir, "next.sock"), daemonRelayOptions{connected: releaseOld})
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := awaitAttachmentExit(t, first, "stdin EOF"); err != nil {
		t.Fatalf("attachment failed on stdin EOF: %v", err)
	}
	select {
	case <-holdingOld:
	case <-time.After(checkpointTimeout):
		t.Fatal("relay did not hold the daemon-side socket after the first CLI exited")
	}

	// The first CLI has exited, but its daemon-side socket stays open until
	// the replacement has dialed the daemon. No sleeps or reconnect attempts.
	second, input := startDaemonAttachment(t, s.dir, bodyBin, nextPath, "reattach-after-eof")
	terminal = s
	terminal.shell, terminal.terminal = second, input
	s.model.release()
	terminal.assertReply(t, terminal.sendLine(t, s.auth.socket, interruptedLine), "concurrent-model-turn")
	assertAttachmentIdentity(t, second, s)
	assertDaemonConversation(t, s, 1)
	if got := s.shell.cmd.Process.Pid; got != pid {
		t.Fatalf("reattach changed daemon PID: got %d, want %d", got, pid)
	}
	if err := second.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := awaitAttachmentExit(t, second, "Ctrl-C"); err != nil {
		t.Fatalf("attachment failed on Ctrl-C: %v", err)
	}
	assertDaemonConversation(t, s, 1)
	// With no terminal process, the original transport still completes a
	// real Core Guard-authorized fixed execution.
	s.assertFixtureSuccess(t, s.auth.socket, "daemon-detached-interrupt")

	// Drop an established local stream (not the daemon listener), leaving
	// the client stdin open. Neither client nor daemon can mistake this for EOF on stdin.
	localRelay, cutLocal := daemonTestUnixRelay(t, socket, filepath.Join(s.dir, "relay.sock"), daemonRelayOptions{})
	third, input := startDaemonAttachment(t, s.dir, bodyBin, localRelay, "reattach-after-interrupt")
	terminal.shell, terminal.terminal = third, input
	terminal.assertReply(t, terminal.sendLine(t, s.auth.socket, afterLine), afterReply)
	// Removing the test relay's downstream connection makes both ends see
	// local socket loss without terminating either process from the test.
	cutLocal()
	if err := awaitAttachmentExit(t, third, "local socket loss"); err != nil {
		t.Fatalf("attachment failed on local socket loss: %v", err)
	}
	assertDaemonConversation(t, s, 1)
	s.assertFixtureSuccess(t, s.auth.socket, "daemon-detached-socket-loss")

	// Cut only the Core transport while no attachment exists. Require the
	// original, still-running daemon to reauthenticate before attaching again.
	s.proxy.cut(t, s.auth.socket)
	resume := awaitAuth(t, s, s.auth.socket)
	if resume.SessionID == s.auth.SessionID {
		t.Fatalf("reused Core transport session %q", resume.SessionID)
	}
	s.shell.assertRunning(t)
	fourth, input := startDaemonAttachment(t, s.dir, bodyBin, socket, "reattach-after-core-drop")
	terminal.shell, terminal.terminal = fourth, input
	sendLine(t, input, afterLine)
	selectSession := s.proxy.awaitFrame(t, "durable conversation selected on replacement WebSocket", func(f frame) bool {
		return f.socket == resume.socket && !f.fromCore && f.Type == "session.select"
	})
	if got := acceptedSession(t, s.proxy, selectSession, "active"); got != s.sid {
		t.Fatalf("selected SID %q after reauthentication, want %q", got, s.sid)
	}
	terminal.assertReply(t, s.awaitLine(t, resume.socket, afterLine), afterReply)
	assertAttachmentIdentity(t, fourth, s)
	s.assertFixtureSuccess(t, resume.socket, "daemon-recovered")
	assertDaemonConversation(t, s, 2)

	// Exercise explicit recovery after real Core refuses a later resume.
	fourth, input, resume = recoverRefusedDaemonChat(t, &s, bodyBin, socket, fourth, input, resume)
	sendLine(t, input, "/close")
	closing := s.proxy.awaitFrame(t, "explicit /close on replacement WebSocket", func(f frame) bool {
		return f.socket == resume.socket && !f.fromCore && f.Type == "session.close"
	})
	if got := acceptedSession(t, s.proxy, closing, "closed"); got != s.sid {
		t.Fatalf("explicit /close closed SID %q, want %q", got, s.sid)
	}
	assertDurableSessionCount(t, s.db, s.bodyID, s.sid, "closed", 2)
	if err := awaitAttachmentExit(t, fourth, "explicit /close"); err != nil || !strings.Contains(fourth.log(), "closed conversation "+s.sid) {
		t.Fatalf("terminal did not confirm close: %v; %s", err, fourth.log())
	}
	if err := s.shell.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := awaitAttachmentExit(t, s.shell, "daemon SIGTERM"); err != nil {
		t.Fatalf("daemon failed on SIGTERM: %v", err)
	}
	if _, err := os.Lstat(socket); !os.IsNotExist(err) {
		t.Fatalf("daemon did not remove its socket: %v", err)
	}
	t.Logf("daemon PID %d kept Body %s through detach and reconnect; detached and recovered execution passed; /close confirmed for replacement SID %s",
		s.shell.cmd.Process.Pid, s.bodyID, s.sid)
}

func assertAttachmentIdentity(t *testing.T, terminal *process, s scenario) {
	t.Helper()
	if want := fmt.Sprintf("attached (body_id=%s session=%s)", s.bodyID, s.sid); !strings.Contains(terminal.log(), want) {
		t.Fatalf("terminal did not report %q: %s", want, terminal.log())
	}
}

func assertDaemonConversation(t *testing.T, s scenario, sockets int) {
	t.Helper()
	s.shell.assertRunning(t)
	s.core.assertRunning(t)
	assertDurableSession(t, s.db, s.bodyID, s.sid, "active")
	if n := s.proxy.socketCount(); n != sockets {
		t.Fatalf("opened %d Core WebSockets, want %d", n, sockets)
	}
	if n := s.proxy.count(func(f frame) bool { return !f.fromCore && f.Type == "session.create" }); n != 1 {
		t.Fatalf("created %d conversations, want exactly one", n)
	}
	if n := s.proxy.count(func(f frame) bool { return !f.fromCore && f.Type == "session.close" }); n != 0 {
		t.Fatalf("sent %d session.close requests before explicit /close", n)
	}
}

func startDaemonAttachment(t *testing.T, dir, bin, socket, label string) (*process, *os.File) {
	t.Helper()
	stdin, input, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	t.Cleanup(func() { _ = input.Close() })
	cmd := exec.Command(bin) // Plain invocation: no flags or subcommand.
	cmd.Env = append(cmd.Environ(), "NEONDOLL_SHELLBODY_SOCKET="+socket)
	return startProcess(t, filepath.Join(dir, label+".log"), stdin, cmd), input
}

func awaitAttachmentExit(t *testing.T, p *process, cause string) error {
	t.Helper()
	select {
	case <-p.done:
		return p.err
	case <-time.After(checkpointTimeout):
		t.Fatalf("attachment did not exit on %s", cause)
		return nil
	}
}

func isUnixSocket(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

func verifyPinnedCore(t *testing.T) {
	t.Helper()
	coreBin, ctlBin := binary(t, "NEONDOLLD"), binary(t, "NEONDOLLCTL")
	for _, bin := range []string{coreBin, ctlBin} {
		info, err := buildinfo.ReadFile(bin)
		if err != nil {
			t.Fatal(err)
		}
		settings := make(map[string]string)
		for _, setting := range info.Settings {
			settings[setting.Key] = setting.Value
		}
		if settings["vcs.revision"] != daemonCoreRevision || settings["vcs.modified"] != "false" {
			t.Fatalf("%s: want clean Core %s, got revision=%q modified=%q", bin, daemonCoreRevision, settings["vcs.revision"], settings["vcs.modified"])
		}
	}
}

type daemonRelayOptions struct {
	holding   chan<- struct{} // If set, hold the daemon-side socket after local detach.
	connected func()          // Called once the daemon-side dial has completed.
}

// daemonTestUnixRelay accepts exactly one client; forwarding bytes unchanged
// lets the test induce socket loss without depending on the attachment protocol.
func daemonTestUnixRelay(t *testing.T, upstream, path string, opts daemonRelayOptions) (string, func()) {
	t.Helper()
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		t.Fatal(err)
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		client, err := listener.Accept()
		if err != nil {
			return
		}
		server, err := net.DialTimeout("unix", upstream, checkpointTimeout)
		if err != nil {
			_ = client.Close()
			return
		}
		if opts.connected != nil {
			opts.connected()
		}
		forwardDone := make(chan bool, 2) // true only for client-side EOF
		go func() { _, err := io.Copy(server, client); forwardDone <- err == nil }()
		go func() { _, _ = io.Copy(client, server); forwardDone <- false }()
		pending := 2
		select {
		case <-stop:
		case clientEOF := <-forwardDone:
			pending--
			if opts.holding != nil && clientEOF {
				close(opts.holding)
				<-stop
			}
		}
		_ = client.Close()
		_ = server.Close()
		for ; pending > 0; pending-- {
			<-forwardDone
		}
	}()
	cut := sync.OnceFunc(func() {
		close(stop)
		_ = listener.Close()
		<-done
	})
	t.Cleanup(cut)
	return path, cut
}

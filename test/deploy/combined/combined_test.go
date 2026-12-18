//go:build linux && integration

package combined

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const checkpointTimeout = 12 * time.Second

func TestCombinedTerminalExecutionRecovery(t *testing.T) {
	bodyBin := binary(t, "NEONDOLL_SHELLBODY")
	s, state := enrollFixture(t, bodyBin, "combined")
	stdin, terminalIn, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	defer terminalIn.Close()
	ws := s.proxy.url()
	s.shell = startProcess(t, filepath.Join(s.dir, "body.log"), stdin, exec.Command(bodyBin,
		"--converse", ws, "--serve-core5", ws, "--state-dir", state, "--doll", "default"))
	s.terminal = terminalIn
	t.Logf("enrolled Body %s; running combined Shell Body PID %d", s.bodyID, s.shell.cmd.Process.Pid)
	s.auth = awaitAuth(t, s, -1)
	create := s.proxy.awaitFrame(t, "combined CLI must open a terminal session on the same authenticated socket", func(f frame) bool {
		return !f.fromCore && f.socket == s.auth.socket && f.Type == "session.create"
	})
	s.sid = acceptedSession(t, s.proxy, create, "active")
	assertDurableSession(t, s.db, s.bodyID, s.sid, "active")
	t.Logf("initial authenticated session %s; durable conversation %s", s.auth.SessionID, s.sid)
	s.run(t)
}

func enrollFixture(t *testing.T, bodyBin, label string) (scenario, string) {
	t.Helper()
	daemonBin := binary(t, "NEONDOLLD")
	ctlBin := binary(t, "NEONDOLLCTL")
	dir, err := os.MkdirTemp("", label+".")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	data := filepath.Join(dir, "d")
	state := filepath.Join(dir, "b")
	admin := filepath.Join(data, "neondoll-admin.sock")
	guard := filepath.Join(dir, "guard.sock")
	if len(admin) >= 108 {
		t.Fatalf("Unix socket path too long: use a shorter TMPDIR (%s)", admin)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close() // Core binds the selected loopback address.
	base := "http://" + address
	model := newModel(t)
	config := fmt.Sprintf(`{
  "core":{"profile":"default","environment":"development","pulse":{"enabled":false}},
  "console":{"enabled":false},
  "inference":{"default_model":"default","models":{"default":{"provider":"openai","model":"default","endpoint":%q,"budget":{"context_tokens":4096,"output_tokens":1024,"required_overhead_tokens":256}}},"tasks":{"interaction":"default","orient":"default","plan":"default","direct_cognition":"default"}},
  "paths":{"state_dir":%q,"secrets_dir":%q,"data_dir":%q},
  "link":{"websocket":{"enabled":true,"listen":%q}},
  "http":{"enabled":true,"listen":%q},"relay":{"enabled":false}
 }`, model.server.URL, filepath.Join(dir, "s"), filepath.Join(dir, "k"), data, address, address)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	core := startProcess(t, filepath.Join(dir, "core.log"), nil, func() *exec.Cmd {
		cmd := exec.Command(daemonBin)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "NEONDOLL_ACCEPTANCE_SOCKET="+guard)
		return cmd
	}())
	await(t, "Core readiness and owner-local acceptance Guard", func() bool {
		core.assertRunning(t)
		for _, path := range []string{admin, guard} {
			if fi, err := os.Stat(path); err != nil || fi.Mode()&os.ModeSocket == 0 {
				return false
			}
		}
		return strings.Contains(core.log(), "neondoll started:")
	})
	invite := run(t, ctlBin, "-socket", admin, "body", "invite", "-expires", "5m", "-permissions", "process.run", "-endpoint", base)
	invitation := filepath.Join(dir, "invite.json")
	if err := os.WriteFile(invitation, []byte(invite), 0600); err != nil {
		t.Fatal(err)
	}
	run(t, bodyBin, "--init", "--state-dir", state, "--name", label+"-acceptance")
	enrollment := run(t, bodyBin, "--enroll", invitation, "--core-url", base, "--state-dir", state)
	match := regexp.MustCompile(`enrolled body_id=([^\s]+)`).FindStringSubmatch(enrollment)
	if len(match) != 2 {
		t.Fatalf("enrollment did not report Body ID: %s", enrollment)
	}
	return scenario{core: core, proxy: newWSRelay(t, "ws://"+address+"/ws"), model: model,
		guard: guard, db: filepath.Join(data, "neondoll.db"), dir: dir, bodyID: match[1]}, state
}

func awaitAuth(t *testing.T, s scenario, previous int) frame {
	t.Helper()
	auth := s.proxy.awaitFrame(t, "authentication and stable Body ID", func(f frame) bool {
		return f.socket != previous && f.fromCore && f.Type == "body.auth.accept"
	})
	if auth.BodyID != s.bodyID || auth.SessionID == "" {
		t.Fatalf("wrong authentication identity: %+v; want Body %q", auth, s.bodyID)
	}
	s.proxy.awaitFrame(t, "capabilities on authenticated socket", func(f frame) bool {
		return f.socket == auth.socket && !f.fromCore && f.Type == "body.capabilities" && f.BodyID == s.bodyID
	})
	return auth
}

func binary(t *testing.T, key string) string {
	t.Helper()
	value := os.Getenv(key)
	if value == "" {
		t.Fatalf("set %s to the built binary path (see README.md)", key)
	}
	path, err := filepath.Abs(value)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func run(t *testing.T, binary string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), checkpointTimeout)
	defer cancel()
	b, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", filepath.Base(binary), args[0], err, b)
	}
	return string(b)
}

func await(t *testing.T, label string, ready func() bool) {
	t.Helper()
	limit := time.Now().Add(checkpointTimeout)
	for !ready() {
		if time.Now().After(limit) {
			t.Fatalf("timed out: %s", label)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type process struct {
	cmd     *exec.Cmd
	done    chan struct{}
	err     error
	logFile string
}

func startProcess(t *testing.T, path string, input io.Reader, cmd *exec.Cmd) *process {
	t.Helper()
	log, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &process{cmd: cmd, done: make(chan struct{}), logFile: path}
	go func() { p.err = cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-p.done:
			case <-time.After(time.Second):
				_ = cmd.Process.Kill()
				<-p.done
			}
		}
		if t.Failed() {
			t.Logf("%s:\n%s", filepath.Base(path), p.log())
		}
	})
	return p
}

func (p *process) log() string { b, _ := os.ReadFile(p.logFile); return string(b) }
func (p *process) assertRunning(t *testing.T) {
	t.Helper()
	select {
	case <-p.done:
		t.Fatalf("%s exited before checkpoint: %v", filepath.Base(p.cmd.Path), p.err)
	default:
	}
}

// The relay forwards unmodified application messages between real clients.
// It observes frame metadata and can sever a specific socket pair without
// touching either process, Core's HTTP/Unix endpoints or the model connection.
type frame struct {
	socket        int
	fromCore      bool
	Type          string          `json:"type"`
	ID            string          `json:"id"`
	BodyID        string          `json:"body_id"`
	SessionID     string          `json:"session_id"`
	CorrelationID string          `json:"correlation_id"`
	Payload       json.RawMessage `json:"payload"`
	Event         json.RawMessage `json:"event"`
}

type socketPair struct{ body, core *websocket.Conn }

func (p socketPair) close() { _ = p.body.Close(); _ = p.core.Close() }

type wsRelay struct {
	server  *httptest.Server
	mu      sync.Mutex
	frames  []frame
	sockets []socketPair
}

func newWSRelay(t *testing.T, upstream string) *wsRelay {
	p := &wsRelay{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dial := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
		core, _, err := dial.DialContext(r.Context(), upstream, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		upgrade := websocket.Upgrader{}
		shell, err := upgrade.Upgrade(w, r, nil)
		if err != nil {
			_ = core.Close()
			return
		}
		pair := socketPair{body: shell, core: core}
		p.mu.Lock()
		p.sockets = append(p.sockets, pair)
		index := len(p.sockets) - 1
		p.mu.Unlock()
		defer pair.close()
		other := make(chan struct{})
		go func() { p.forward(index, false, shell, core); pair.close(); close(other) }()
		p.forward(index, true, core, shell)
		pair.close()
		<-other
	}))
	t.Cleanup(func() {
		p.mu.Lock()
		for _, pair := range p.sockets {
			pair.close()
		}
		p.mu.Unlock()
		p.server.Close()
	})
	return p
}

func (p *wsRelay) url() string { return "ws" + strings.TrimPrefix(p.server.URL, "http") + "/ws" }

func (p *wsRelay) forward(socket int, fromCore bool, source, dest *websocket.Conn) {
	for {
		kind, raw, err := source.ReadMessage()
		if err != nil {
			return
		}
		f := frame{socket: socket, fromCore: fromCore}
		if json.Unmarshal(raw, &f) == nil {
			p.mu.Lock()
			p.frames = append(p.frames, f)
			p.mu.Unlock()
		}
		if err := dest.WriteMessage(kind, raw); err != nil {
			return
		}
	}
}

func (p *wsRelay) awaitFrame(t *testing.T, name string, match func(frame) bool) (found frame) {
	t.Helper()
	await(t, name, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, f := range p.frames {
			if match(f) {
				found = f
				return true
			}
		}
		return false
	})
	return
}

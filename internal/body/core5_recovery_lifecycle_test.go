package body

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/auth"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/execution"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/execution/process"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/link/core5"
	"github.com/gorilla/websocket"
)

func TestCore5RecoveryWaitsForCleanupAndDoesNotReplay(t *testing.T) {
	corePub, corePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, bodyPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const bodyID, coreID = "recovery-body", "recovery-core"

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	peers := make(chan *websocket.Conn)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		select {
		case peers <- conn:
		case <-ctx.Done():
			_ = conn.Close()
		}
	}))
	defer server.Close()
	defer cancel() // Release any upgrade handler before server.Close on failure.
	acceptPeer := func() *websocket.Conn {
		t.Helper()
		select {
		case peer := <-peers:
			t.Cleanup(func() { _ = peer.Close() })
			_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
			_ = peer.SetWriteDeadline(time.Now().Add(5 * time.Second))
			return peer
		case <-time.After(5 * time.Second):
			t.Fatal("recovery did not open WebSocket")
			return nil
		}
	}
	authenticatePeer := func(peer *websocket.Conn, sessionID string) {
		t.Helper()
		readType := func(want string) {
			t.Helper()
			var frame core5.Envelope
			if err := peer.ReadJSON(&frame); err != nil || string(frame.Type) != want {
				t.Fatalf("expected %s, got %s (%v)", want, frame.Type, err)
			}
		}
		var hello auth.Hello
		readCanonicalAuthFrame(t, peer, auth.TypeHello, &hello)
		challenge := auth.Challenge{
			Version: auth.Version, Type: auth.TypeChallenge, CoreID: coreID, BodyID: bodyID, SessionID: sessionID,
			BodyNonce: hello.BodyNonce, CoreNonce: mustNonceForCore5(t),
			ExpiresAt: time.Now().Add(time.Minute), Algorithm: auth.AlgorithmEd25519,
		}
		if err := auth.SignChallenge(corePriv, &challenge); err != nil {
			t.Fatal(err)
		}
		if err := peer.WriteJSON(challenge); err != nil {
			t.Fatal(err)
		}
		readType(auth.TypeProof)
		accept := auth.Accept{
			Version: auth.Version, Type: auth.TypeAccept, CoreID: coreID, BodyID: bodyID,
			SessionID: sessionID, Status: auth.StatusAuthenticated,
		}
		if err := auth.SignAccept(corePriv, &accept); err != nil {
			t.Fatal(err)
		}
		if err := peer.WriteJSON(accept); err != nil {
			t.Fatal(err)
		}
		readType(core5.TypeCapabilitiesAdvertisement)
	}

	cfg := Core5RecoveryConfig{
		URL: "ws" + strings.TrimPrefix(server.URL, "http"),
		Creds: Core5Credentials{
			BodyID: bodyID, CoreID: coreID, PrivateKey: bodyPriv, CorePublicKey: corePub,
		},
		Adapter: execution.NewCore5(process.NewExecutor(), time.Minute), Advertised: execution.AdvertisedCore5(),
		ReconnectDelay: time.Millisecond, Jitter: -1,
	}
	done := make(chan error, 1)
	go func() { done <- RunCore5Recovery(ctx, cfg) }()
	first := acceptPeer()
	authenticatePeer(first, "first")
	interrupted, marker, _ := gatedCore5Request(t, "interrupted")
	sendCore5Request(t, first, interrupted)
	pid := waitCore5PID(t, marker)
	_ = first.Close()

	second := acceptPeer()
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Fatalf("recovery dialed before the previous process %d was reaped: %v", pid, err)
	}
	authenticatePeer(second, "replacement")
	// Reuse the execution ID deliberately under Core's new request. If the
	// old gated command were replayed, it would remain in flight and block
	// this new request, or overwrite its recorded PID.
	fresh := core5Request("fresh", interrupted.Payload.ExecutionID, "printf", "%s", "recovered")
	sendCore5Request(t, second, fresh)
	if got := requireCore5Result(t, second, fresh, core5.ExecutionStatusSuccess); got.Payload.Result["stdout"] != "recovered" {
		t.Fatalf("unexpected result after recovery: %+v", got)
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("recovery shutdown returned %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("recovery did not stop")
	}
	if got := waitCore5PID(t, marker); got != pid {
		t.Fatalf("interrupted request ran again (original PID %d, new PID %d)", pid, got)
	}
}

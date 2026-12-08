package body

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/auth"
	"github.com/gorilla/websocket"
)

func TestCore5AuthSendsCanonicalFrames(t *testing.T) {
	corePub, corePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	bodyPub, bodyPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const bodyID, coreID, sessionID = "test-body", "test-core", "test-session"
	peers := make(chan *websocket.Conn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		select {
		case peers <- peer:
		case <-ctx.Done():
			_ = peer.Close()
		}
	}))
	defer server.Close()
	defer cancel()
	session, err := DialCore5("ws"+strings.TrimPrefix(server.URL, "http"), Core5Credentials{
		BodyID: bodyID, CoreID: coreID, CorePublicKey: corePub, PrivateKey: bodyPriv,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	var peer *websocket.Conn
	select {
	case peer = <-peers:
	case <-ctx.Done():
		t.Fatal("WebSocket not accepted")
	}
	defer peer.Close()
	deadline, _ := ctx.Deadline()
	_ = peer.SetReadDeadline(deadline)
	_ = peer.SetWriteDeadline(deadline)

	type handshakeResult struct {
		id  string
		err error
	}
	done := make(chan handshakeResult, 1)
	go func() {
		id, err := session.Authenticate(ctx)
		done <- handshakeResult{id, err}
	}()

	var hello auth.Hello
	readCanonicalAuthFrame(t, peer, auth.TypeHello, &hello)
	if hello.Type != auth.TypeHello || hello.Version != auth.Version || hello.BodyID != bodyID || hello.BodyNonce == "" || !slices.Equal(hello.Algorithms, []string{auth.AlgorithmEd25519}) {
		t.Errorf("incorrect top-level hello: %+v", hello)
	}
	bodyNonce := hello.BodyNonce
	if bodyNonce == "" {
		// Still inspect the proof when testing the old, malformed hello.
		bodyNonce = mustNonceForCore5(t)
	}
	challenge := auth.Challenge{
		Version: auth.Version, Type: auth.TypeChallenge, BodyID: bodyID, CoreID: coreID, SessionID: sessionID,
		BodyNonce: bodyNonce, CoreNonce: mustNonceForCore5(t), Algorithm: auth.AlgorithmEd25519,
		ExpiresAt: time.Now().Add(auth.ChallengeLifetime),
	}
	if err := auth.SignChallenge(corePriv, &challenge); err != nil {
		t.Fatal(err)
	}
	if err := peer.WriteJSON(challenge); err != nil {
		t.Fatal(err)
	}

	var proof auth.Proof
	readCanonicalAuthFrame(t, peer, auth.TypeProof, &proof)
	want := *auth.BuildProof(challenge, coreID)
	want.Signature = proof.Signature
	if proof != want {
		t.Errorf("incorrect top-level proof: %+v, want %+v", proof, want)
	}
	if err := auth.VerifyProof(bodyPub, proof); err != nil {
		t.Errorf("top-level proof signature did not verify: %v", err)
	}
	accept := auth.Accept{
		Version: auth.Version, Type: auth.TypeAccept, BodyID: bodyID, CoreID: coreID,
		SessionID: sessionID, Status: auth.StatusAuthenticated,
	}
	if err := auth.SignAccept(corePriv, &accept); err != nil {
		t.Fatal(err)
	}
	if err := peer.WriteJSON(accept); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if result.err != nil || result.id != sessionID {
			t.Fatalf("Authenticate = (%q, %v), want (%q, nil)", result.id, result.err, sessionID)
		}
	case <-ctx.Done():
		t.Fatal("handshake did not complete")
	}
}

func readCanonicalAuthFrame(t *testing.T, peer *websocket.Conn, kind string, dst any) {
	t.Helper()
	opcode, data, err := peer.ReadMessage()
	if err != nil {
		t.Fatalf("read %s: %v", kind, err)
	}
	if opcode != websocket.TextMessage {
		t.Errorf("%s: got opcode %d, want text", kind, opcode)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("decode %s fields: %v", kind, err)
	}
	if _, ok := fields["payload"]; ok {
		t.Errorf("%s has a payload wrapper; authentication fields must be top-level", kind)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("decode %s: %v", kind, err)
	}
}

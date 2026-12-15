package body

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/auth"
	"github.com/gorilla/websocket"
)

func TestCore5AuthRejectsInvalidTranscript(t *testing.T) {
	for _, tc := range []struct {
		name           string
		challenge      func(*auth.Challenge)
		accept         func(*auth.Accept)
		unpinnedCoreID bool
		want           string
	}{
		{name: "challenge type", challenge: func(c *auth.Challenge) { c.Type = auth.TypeAccept }, want: "challenge type"},
		{name: "challenge version", challenge: func(c *auth.Challenge) { c.Version++ }, want: "challenge version"},
		{name: "challenge body", challenge: func(c *auth.Challenge) { c.BodyID = "other-body" }, want: "challenge body_id"},
		{name: "challenge core", challenge: func(c *auth.Challenge) { c.CoreID = "other-core" }, want: "challenge core_id"},
		{name: "challenge nonce", challenge: func(c *auth.Challenge) { c.BodyNonce = c.CoreNonce }, want: "challenge body_nonce"},
		{name: "challenge session", challenge: func(c *auth.Challenge) { c.SessionID = "" }, want: "challenge session_id"},
		{name: "challenge algorithm", challenge: func(c *auth.Challenge) { c.Algorithm = "unsupported" }, want: "challenge algorithm"},
		{name: "accept type", accept: func(a *auth.Accept) { a.Type = auth.TypeChallenge }, want: "accept type"},
		{name: "accept version", accept: func(a *auth.Accept) { a.Version++ }, want: "accept version"},
		{name: "accept body", accept: func(a *auth.Accept) { a.BodyID = "other-body" }, want: "accept body_id"},
		{name: "accept core", accept: func(a *auth.Accept) { a.CoreID = "other-core" }, want: "accept core_id"},
		{name: "accept core without configured ID", unpinnedCoreID: true, accept: func(a *auth.Accept) { a.CoreID = "other-core" }, want: "accept core_id"},
		{name: "accept session", accept: func(a *auth.Accept) { a.SessionID = "other-session" }, want: "accept session_id"},
		{name: "accept denied", accept: func(a *auth.Accept) { a.Status = "denied" }, want: "status is not authenticated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			creds, corePriv := core5AuthTestKeys(t)
			coreID := creds.CoreID
			if tc.unpinnedCoreID {
				creds.CoreID = ""
			}
			peer, result := startCore5AuthTest(t, creds, 5*time.Second)
			var hello auth.Hello
			readCanonicalAuthFrame(t, peer, auth.TypeHello, &hello)
			challenge := newCore5TestChallenge(t, hello, coreID)
			if tc.challenge != nil {
				tc.challenge(&challenge)
			}
			writeCore5TestChallenge(t, peer, corePriv, challenge)
			if tc.challenge != nil {
				if _, _, err := peer.ReadMessage(); err == nil {
					t.Error("Body sent a frame in response to an invalid challenge")
					_ = peer.Close()
				}
			} else {
				var proof auth.Proof
				readCanonicalAuthFrame(t, peer, auth.TypeProof, &proof)
				accept := auth.Accept{
					Version: auth.Version, Type: auth.TypeAccept, BodyID: challenge.BodyID, CoreID: challenge.CoreID,
					SessionID: challenge.SessionID, Status: auth.StatusAuthenticated,
				}
				tc.accept(&accept)
				if err := auth.SignAccept(corePriv, &accept); err != nil {
					t.Fatal(err)
				}
				if err := peer.WriteJSON(accept); err != nil {
					t.Fatal(err)
				}
			}
			got := result()
			if got.id != "" || !IsPermanent(got.err) || !strings.Contains(got.err.Error(), tc.want) {
				t.Fatalf("authentication = (%q, %v), want permanent %s rejection", got.id, got.err, tc.want)
			}
		})
	}
}

type core5AuthTestResult struct {
	id  string
	err error
}

func core5AuthTestKeys(t *testing.T) (Core5Credentials, ed25519.PrivateKey) {
	t.Helper()
	corePub, corePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, bodyPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return Core5Credentials{BodyID: "test-body", CoreID: "test-core", CorePublicKey: corePub, PrivateKey: bodyPriv}, corePriv
}

func startCore5AuthTest(t *testing.T, creds Core5Credentials, timeout time.Duration) (*websocket.Conn, func() core5AuthTestResult) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	peers := make(chan *websocket.Conn)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := testUpgrader.Upgrade(w, r, nil)
		if err == nil {
			select {
			case peers <- peer:
			case <-ctx.Done():
				_ = peer.Close()
			}
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(cancel)
	done := make(chan core5AuthTestResult, 1)
	go func() {
		s, id, err := authenticateCore5(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), creds, nil)
		if s != nil {
			_ = s.Close()
		}
		done <- core5AuthTestResult{id, err}
	}()
	select {
	case peer := <-peers:
		t.Cleanup(func() { _ = peer.Close() })
		deadline, _ := ctx.Deadline()
		_ = peer.SetReadDeadline(deadline)
		_ = peer.SetWriteDeadline(deadline)
		return peer, func() core5AuthTestResult {
			select {
			case got := <-done:
				return got
			case <-ctx.Done():
				t.Fatal("authentication did not finish")
				return core5AuthTestResult{}
			}
		}
	case <-ctx.Done():
		t.Fatal("WebSocket not accepted")
		return nil, nil
	}
}

func newCore5TestChallenge(t *testing.T, hello auth.Hello, coreID string) auth.Challenge {
	t.Helper()
	return auth.Challenge{
		Version: auth.Version, Type: auth.TypeChallenge, BodyID: hello.BodyID, CoreID: coreID, SessionID: "test-session",
		BodyNonce: hello.BodyNonce, CoreNonce: mustNonceForCore5(t), Algorithm: auth.AlgorithmEd25519,
		ExpiresAt: time.Now().Add(auth.ChallengeLifetime),
	}
}

func writeCore5TestChallenge(t *testing.T, peer *websocket.Conn, corePriv ed25519.PrivateKey, challenge auth.Challenge) {
	t.Helper()
	if err := auth.SignChallenge(corePriv, &challenge); err != nil {
		t.Fatal(err)
	}
	if err := peer.WriteJSON(challenge); err != nil {
		t.Fatal(err)
	}
}

func TestCore5AuthClassifiesHandshakeClose(t *testing.T) {
	for _, tc := range []struct {
		name       string
		afterProof bool
		code       int
		reset      bool
		permanent  bool
	}{
		{name: "going away before challenge", code: websocket.CloseGoingAway},
		{name: "going away before accept", afterProof: true, code: websocket.CloseGoingAway},
		{name: "server restart before accept", afterProof: true, code: websocket.CloseServiceRestart},
		{name: "transport reset before challenge", reset: true},
		{name: "transport reset before accept", afterProof: true, reset: true},
		{name: "Core rejects hello silently", permanent: true},
		{name: "Core rejects proof silently", afterProof: true, permanent: true},
		{name: "explicit policy rejection", afterProof: true, code: websocket.ClosePolicyViolation, permanent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			creds, corePriv := core5AuthTestKeys(t)
			peer, result := startCore5AuthTest(t, creds, 5*time.Second)
			var hello auth.Hello
			readCanonicalAuthFrame(t, peer, auth.TypeHello, &hello)
			if tc.afterProof {
				writeCore5TestChallenge(t, peer, corePriv, newCore5TestChallenge(t, hello, creds.CoreID))
				var proof auth.Proof
				readCanonicalAuthFrame(t, peer, auth.TypeProof, &proof)
			}
			if tc.code != 0 {
				if err := peer.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(tc.code, ""), time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
			} else {
				if tc.reset {
					if err := peer.UnderlyingConn().(*net.TCPConn).SetLinger(0); err != nil {
						t.Fatal(err)
					}
				}
				if err := peer.Close(); err != nil {
					t.Fatal(err)
				}
			}
			got := result()
			if got.id != "" || got.err == nil || IsPermanent(got.err) != tc.permanent {
				t.Fatalf("authentication = (%q, %v), want error with permanent=%v", got.id, got.err, tc.permanent)
			}
		})
	}
}

func TestCore5AuthHandshakeTimeoutIsTransient(t *testing.T) {
	creds, _ := core5AuthTestKeys(t)
	// Give the handshake's own 10-second limit time to fire before the caller's.
	peer, result := startCore5AuthTest(t, creds, 15*time.Second)
	var hello auth.Hello
	readCanonicalAuthFrame(t, peer, auth.TypeHello, &hello)
	got := result()
	if got.id != "" || IsPermanent(got.err) || !errors.Is(got.err, context.DeadlineExceeded) {
		t.Fatalf("authentication = (%q, %v), want transient handshake deadline", got.id, got.err)
	}
}

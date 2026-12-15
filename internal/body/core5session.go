// Package body provides the Shell Body's interaction with Core 5 over the Doll Link.
package body

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/auth"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/execution"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/link/core5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// Core5Session is Shell Body's canonical Core 5 Doll Link connection. It
// connects to Core at /ws, performs Body Authentication v1 in-band using its
// enrolled Ed25519 identity, advertises capabilities, and handles inbound
// execution.request messages, replying with correlated execution.result
// messages.
//
// M12.1d: Tracks in-flight executions and cancels them on transport
// disconnect. The process executor is responsible for reaping child processes
// when the context is cancelled. No automatic replay of interrupted executions.
type Core5Session struct {
	conn          *websocket.Conn
	bodyID        string
	privateKey    ed25519.PrivateKey
	coreID        string
	corePublicKey ed25519.PublicKey
	adapter       *execution.Core5Adapter

	writeMu sync.Mutex // Gorilla permits one concurrent data writer.

	stateMu      sync.Mutex // Serializes admission with shutdown.
	closing      bool
	inFlightExec map[string]core5Execution // keyed by execution ID
	workers      sync.WaitGroup
	shutdown     sync.Once
	closeErr     error
}

type core5Execution struct {
	requestID string
	cancel    context.CancelFunc
}

const core5WriteTimeout = 10 * time.Second

// DialCore5 connects to Core's /ws endpoint. Authentication is not started
// until Authenticate is called.
func DialCore5(url string, creds Core5Credentials, adapter *execution.Core5Adapter) (*Core5Session, error) {
	return dialCore5(context.Background(), url, creds, adapter)
}

func dialCore5(ctx context.Context, url string, creds Core5Credentials, adapter *execution.Core5Adapter) (*Core5Session, error) {
	if len(creds.CorePublicKey) == 0 {
		return nil, fmt.Errorf("body: Core public key is required for authentication")
	}
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, url, nil)
	if err != nil {
		return nil, fmt.Errorf("body: dial %s: %w", url, err)
	}
	return &Core5Session{
		conn:          conn,
		bodyID:        creds.BodyID,
		privateKey:    creds.PrivateKey,
		coreID:        creds.CoreID,
		corePublicKey: creds.CorePublicKey,
		adapter:       adapter,
		inFlightExec:  make(map[string]core5Execution),
	}, nil
}

// Authenticate performs the Body Authentication v1 handshake.
// Returns the session id assigned by Core on success.
func (s *Core5Session) Authenticate(ctx context.Context) (string, error) {
	// Send body.auth.hello
	hello, err := auth.BuildHello(s.bodyID)
	if err != nil {
		return "", fmt.Errorf("body: build hello: %w", err)
	}

	// Body Auth v1 frames are sent directly, without a Doll Link envelope.
	if err := s.writeFrame(ctx, hello); err != nil {
		return "", fmt.Errorf("body: send hello: %w", err)
	}

	// Read the challenge frame from Core
	challengeData, err := s.readAuthFrame("challenge")
	if err != nil {
		return "", err
	}

	var challenge auth.Challenge
	if err := json.Unmarshal(challengeData, &challenge); err != nil {
		return "", rejectCore5Authentication("body: unmarshal challenge: %w", err)
	}

	// Verify Core's signature on the challenge
	if err := auth.VerifyChallenge(s.corePublicKey, challenge); err != nil {
		return "", rejectCore5Authentication("body: invalid challenge: %w", err)
	}
	// A signed challenge is only valid for the hello on this connection.
	switch {
	case challenge.Type != auth.TypeChallenge:
		return "", rejectCore5Authentication("body: invalid challenge type %q", challenge.Type)
	case challenge.Version != hello.Version:
		return "", rejectCore5Authentication("body: invalid challenge version %d", challenge.Version)
	case challenge.BodyID != hello.BodyID:
		return "", rejectCore5Authentication("body: challenge body_id does not match hello")
	case challenge.CoreID == "" || (s.coreID != "" && challenge.CoreID != s.coreID):
		return "", rejectCore5Authentication("body: invalid challenge core_id")
	case challenge.BodyNonce != hello.BodyNonce:
		return "", rejectCore5Authentication("body: challenge body_nonce does not match hello")
	case challenge.SessionID == "":
		return "", rejectCore5Authentication("body: missing challenge session_id")
	case challenge.Algorithm != auth.AlgorithmEd25519:
		return "", rejectCore5Authentication("body: invalid challenge algorithm %q", challenge.Algorithm)
	}

	// Send the proof frame
	proof := auth.BuildProof(challenge, s.coreID)
	if err := auth.SignProof(s.privateKey, proof); err != nil {
		return "", rejectCore5Authentication("body: sign proof: %w", err)
	}

	if err := s.writeFrame(ctx, proof); err != nil {
		return "", fmt.Errorf("body: send proof: %w", err)
	}

	// Read the accept frame
	acceptData, err := s.readAuthFrame("accept")
	if err != nil {
		return "", err
	}

	var accept auth.Accept
	if err := json.Unmarshal(acceptData, &accept); err != nil {
		return "", rejectCore5Authentication("body: unmarshal accept: %w", err)
	}

	// Verify Core's signature on the accept
	if err := auth.VerifyAccept(s.corePublicKey, accept); err != nil {
		return "", rejectCore5Authentication("body: invalid accept: %w", err)
	}

	// Accept does not carry nonces; its signed identifiers must match the proof.
	switch {
	case accept.Type != auth.TypeAccept:
		return "", rejectCore5Authentication("body: invalid accept type %q", accept.Type)
	case accept.Version != proof.Version:
		return "", rejectCore5Authentication("body: invalid accept version %d", accept.Version)
	case accept.BodyID != proof.BodyID:
		return "", rejectCore5Authentication("body: accept body_id does not match proof")
	case accept.CoreID != proof.CoreID:
		return "", rejectCore5Authentication("body: accept core_id does not match proof")
	case accept.SessionID != proof.SessionID:
		return "", rejectCore5Authentication("body: accept session_id does not match proof")
	}

	return accept.SessionID, nil
}

func rejectCore5Authentication(format string, args ...any) error {
	return &PermanentError{Op: "authenticate", Err: fmt.Errorf(format, args...)}
}

func (s *Core5Session) readAuthFrame(stage string) ([]byte, error) {
	data, err := s.readFrame()
	if err == nil {
		return data, nil
	}
	// Core v1 rejects a hello/proof by closing TCP without a WebSocket close
	// frame. Gorilla reports this as synthetic 1006. A bare EOF is therefore
	// ambiguous; preserve fail-closed behavior until Core signals rejection
	// explicitly. Resets, timeouts, and going-away/restart closes are retryable.
	if websocket.IsCloseError(err, websocket.CloseAbnormalClosure, websocket.ClosePolicyViolation) {
		return nil, rejectCore5Authentication("body: read %s: %w", stage, err)
	}
	return nil, fmt.Errorf("body: read %s: %w", stage, err)
}

// AdvertiseCapabilities sends the body.capabilities advertisement to Core.
func (s *Core5Session) AdvertiseCapabilities(ctx context.Context, caps []core5.Capability) error {
	advertisement := core5.CapabilitiesAdvertisement{
		Type:      core5.TypeCapabilitiesAdvertisement,
		ID:        uuid.NewString(),
		Timestamp: time.Now().UTC(),
		BodyID:    s.bodyID,
		Payload: core5.CapabilitiesPayload{
			Capabilities: caps,
		},
	}
	return s.writeFrame(ctx, advertisement)
}

// Serve handles messages until the session closes, then joins all execution
// workers before recovery can dial a replacement.
func (s *Core5Session) Serve(ctx context.Context) error {
	return s.serve(ctx, nil)
}

func (s *Core5Session) serve(ctx context.Context, route func(string, []byte) error) error {
	stop := context.AfterFunc(ctx, s.beginShutdown)
	defer func() {
		stop()
		_ = s.Close()
	}()
	for ctx.Err() == nil {
		data, err := s.readFrame()
		if err == nil {
			err = s.handleMessage(ctx, data, route)
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
	}
	return ctx.Err()
}

func (s *Core5Session) handleMessage(ctx context.Context, data []byte, route func(string, []byte) error) error {
	var envelope core5.Envelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return fmt.Errorf("unmarshal envelope: %w", err)
	}

	switch envelope.Type {
	case core5.TypeExecutionRequest:
		return s.handleExecutionRequest(ctx, data)
	default:
		if route != nil {
			return route(string(envelope.Type), data)
		}
		// Ignore unknown message types
		return nil
	}
}

// Independent requests run asynchronously so Serve can detect a broken
// transport even while commands are running.
func (s *Core5Session) handleExecutionRequest(ctx context.Context, data []byte) error {
	var req core5.ExecutionRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("unmarshal execution.request: %w", err)
	}

	s.stateMu.Lock()
	if s.closing || ctx.Err() != nil {
		s.stateMu.Unlock()
		return fmt.Errorf("connection closed")
	}
	executionID := req.Payload.ExecutionID
	if active, exists := s.inFlightExec[executionID]; exists {
		if active.requestID == req.ID {
			s.stateMu.Unlock()
			// An identical correlation key must not complete the original
			// request with a duplicate failure. Only the original can reply.
			return nil
		}
		s.workers.Add(1)
		s.stateMu.Unlock()
		result := &core5.ExecutionResult{
			Type:          core5.TypeExecutionResult,
			ID:            uuid.NewString(),
			Timestamp:     time.Now().UTC(),
			DollID:        req.DollID,
			BodyID:        req.BodyID,
			CorrelationID: req.ID,
			Payload: core5.ExecutionResultPayload{
				ExecutionID: req.Payload.ExecutionID,
				Status:      core5.ExecutionStatusFailed,
				Result: map[string]any{
					"error": "execution ID is already in progress",
				},
			},
		}
		go func() {
			defer s.workers.Done()
			if err := s.writeFrame(ctx, result); err != nil {
				s.beginShutdown()
			}
		}()
		return nil
	}

	execCtx, cancel := context.WithCancel(ctx)
	s.inFlightExec[executionID] = core5Execution{requestID: req.ID, cancel: cancel}
	s.workers.Add(1)
	s.stateMu.Unlock()

	go func() {
		defer s.workers.Done()
		defer func() {
			cancel()
			s.stateMu.Lock()
			delete(s.inFlightExec, executionID)
			s.stateMu.Unlock()
		}()
		result := s.adapter.Handle(execCtx, &req)
		if err := s.writeFrame(execCtx, result); err != nil {
			// Wake the read loop and other workers. This worker cannot
			// call Close, which would wait for the worker itself.
			s.beginShutdown()
		}
	}()
	return nil
}

func (s *Core5Session) beginShutdown() {
	s.shutdown.Do(func() {
		s.stateMu.Lock()
		s.closing = true // No worker may be added once Close can start waiting.
		for _, active := range s.inFlightExec {
			active.cancel()
		}
		s.stateMu.Unlock()

		// Gorilla permits Close alongside reads and writes. Never acquire
		// writeMu here: the writer may be blocked on the socket.
		s.closeErr = s.conn.Close()
	})
}

func (s *Core5Session) writeFrame(ctx context.Context, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := time.Now().Add(core5WriteTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := s.conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	return s.conn.WriteMessage(websocket.TextMessage, data)
}

func (s *Core5Session) readFrame() ([]byte, error) {
	_, data, err := s.conn.ReadMessage()
	return data, err
}

// Close stops admission, closes the transport, and joins all execution workers.
// It is safe to call repeatedly or concurrently with Serve.
func (s *Core5Session) Close() error {
	s.beginShutdown()
	s.workers.Wait()
	return s.closeErr
}

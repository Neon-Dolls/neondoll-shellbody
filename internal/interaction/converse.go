// Package interaction gives the Shell Body an interactive conversation mode
// (Milestones M11.1 — Real Terminal Conversation, and M11.2 — Persistent
// Terminal Sessions).
//
// A human types lines into the terminal; each line travels as a real Core 5
// Interaction Session message over the authenticated Doll Link WebSocket
// (session.create → interaction → session.close) and the Core's Doll response
// is displayed. The wire structs are mirrored from the real Core 5 types in
// internal/link/core5; no neondoll production import is made.
//
// M11.2 preserves the Core Interaction Session across temporary transport
// disconnects. The conversation holds the active session id in memory (it is
// durable Core state, owned by this Body, never written to disk by the Body).
// On a transport drop it re-dials and re-authenticates through the same
// recovery machinery (DialFrameSession + bounded backoff), then re-selects the
// existing session by id and verifies it is still active and owned by this
// Body before sending further input. If Core reports the session
// closed/revoked/unavailable, or a reconnection fails permanently, the
// conversation fails explicitly and never silently creates a replacement
// session. An interrupted request is never resent and never assumed to have
// succeeded.
//
// The conversation drives any transport that satisfies the narrow Session
// surface (write a JSON frame, read the next frame interruptibly, close). The
// CLI adapts an authenticated body.Core4Session via a Dialer; tests use a
// scripted fake.
package interaction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/body"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/link/core5"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/terminal"
	"github.com/google/uuid"
)

// SendErrorKind distinguishes why a SendLine did not get a normal reply.
type SendErrorKind string

const (
	ErrNone      SendErrorKind = ""
	ErrCore      SendErrorKind = "core"      // Core rejected the interaction; transport is alive
	ErrTransport SendErrorKind = "transport" // the connection failed; the conversation drops it and reconnects
)

// StatusReporter receives terminal connection status transitions.
// All methods are called on the caller's goroutine; implementations must be
// safe for concurrent use if shared. Methods must not block indefinitely.
// Diagnostics go to stderr; Doll conversation goes to stdout.
type StatusReporter interface {
	// OnConnected is called when a fresh session is established.
	OnConnected(sessionID string)
	// OnDisconnected is called when the transport connection drops.
	OnDisconnected()
	// OnReconnecting is called when a reconnection attempt starts.
	OnReconnecting()
	// OnResumed is called when the existing session is successfully re-selected
	// after a transport drop. The sessionID confirms continuity.
	OnResumed(sessionID string)
	// OnPermanentFailure is called when recovery is impossible (Core rejection
	// or permanent auth failure). The conversation ends; no further attempts.
	OnPermanentFailure(reason string)
}

// NopReporter discards all status events. Used when no reporter is provided.
type NopReporter struct{}

func (NopReporter) OnConnected(sessionID string)     {}
func (NopReporter) OnDisconnected()                  {}
func (NopReporter) OnReconnecting()                  {}
func (NopReporter) OnResumed(sessionID string)       {}
func (NopReporter) OnPermanentFailure(reason string) {}

// StatusReporterFunc adapts a function to the StatusReporter interface.
type StatusReporterFunc func(status string)

func (f StatusReporterFunc) OnConnected(sessionID string) {
	f(fmt.Sprintf("connected (session=%s)", sessionID))
}
func (f StatusReporterFunc) OnDisconnected() { f("disconnected") }
func (f StatusReporterFunc) OnReconnecting() { f("reconnecting...") }
func (f StatusReporterFunc) OnResumed(sessionID string) {
	f(fmt.Sprintf("resumed (session=%s)", sessionID))
}
func (f StatusReporterFunc) OnPermanentFailure(reason string) {
	f(fmt.Sprintf("permanent failure: %s", reason))
}

// Session is the minimal transport surface the conversation needs. It is
// satisfied by an authenticated body.Core4Session and by test fakes.
type Session struct {
	Write func(ctx context.Context, value any) error
	Read  func(ctx context.Context) ([]byte, error)
	// Close shuts down the transport and joins its workers before returning.
	Close func() error
	// Done is optional; a closed channel reports that the transport has stopped.
	Done <-chan struct{}
}

// Dialer produces a fresh authenticated Core transport for a (re)connect. Each
// call re-dials the /ws endpoint, performs a fresh Body Authentication v1
// handshake, and re-advertises capabilities — it is the existing recovery
// machinery (body.Core4Session via DialFrameSession in the CLI; scripted fakes
// in tests). The CLI wraps this so a reconnect re-authenticates rather than
// reusing a stale, possibly-revoked credential on a dead socket.
// A returned transport may use ctx for its lifetime, not just its handshake.
type Dialer func(ctx context.Context) (Session, error)

// OpenResult names the fields of a completed session open.
type OpenResult struct {
	SessionID string
}

// OpenSession creates a fresh Core 5 Interaction Session and returns its
// session_id. Failures (transport or an explicit Core rejection) are surfaced
// as an error, so a revoked/unavailable session control fails closed.
func OpenSession(ctx context.Context, that Session, requestID string) (string, error) {
	req := core5.SessionRequest{
		Version: core5.SessionControlVersion,
		Type:    core5.TypeCreate,
		ID:      requestID,
		Payload: core5.SessionRequestPayload{},
	}
	if err := that.Write(ctx, req); err != nil {
		return "", fmt.Errorf("body: interaction: session.create: %w", err)
	}
	for {
		msg, err := that.Read(ctx)
		if err != nil {
			return "", fmt.Errorf("body: interaction: await session.result: %w", err)
		}
		fr := decodeInbound(msg)
		switch fr.Kind {
		case "result":
			if fr.Result.CorrelationID != requestID {
				continue
			}
			if fr.Result.Payload.Status != core5.StatusOK {
				return "", sessionControlError(fr.Result.Payload.Error)
			}
			if fr.Result.Payload.Session == nil {
				return "", fmt.Errorf("body: interaction: session.create returned no session")
			}
			return fr.Result.Payload.Session.ID, nil
		default:
			continue // events and unrelated frames are not this response
		}
	}
}

// SelectSession re-activates an existing Core 5 Interaction Session by its id
// (session.select) and returns the session id on success (currently the same
// id). Core is the single authority on whether the session may be resumed: it
// only selects a session that is owned by the authenticated Body AND still
// active. A missing, foreign (owned by another Body identity), closed, or
// revoked session returns Status=error with code session_unavailable — and,
// because Core discloses no detail for foreign sessions, the caller can never
// distinguish why a resume was refused, so it must fail explicitly rather than
// guess. Selecting never creates a replacement.
func SelectSession(ctx context.Context, that Session, requestID, sessionID string) (string, error) {
	req := core5.SessionRequest{
		Version: core5.SessionControlVersion,
		Type:    core5.TypeSelect,
		ID:      requestID,
		Payload: core5.SessionRequestPayload{
			SessionID: sessionID,
		},
	}
	if err := that.Write(ctx, req); err != nil {
		return "", fmt.Errorf("body: interaction: session.select: %w", err)
	}
	for {
		msg, err := that.Read(ctx)
		if err != nil {
			return "", fmt.Errorf("body: interaction: await session.select result: %w", err)
		}
		fr := decodeInbound(msg)
		switch fr.Kind {
		case "result":
			if fr.Result.CorrelationID != requestID {
				continue
			}
			if fr.Result.Payload.Status != core5.StatusOK {
				return "", sessionControlError(fr.Result.Payload.Error)
			}
			if fr.Result.Payload.Session == nil {
				return "", fmt.Errorf("body: interaction: session.select returned no session")
			}
			if fr.Result.Payload.Session.Status != "active" {
				return "", fmt.Errorf("body: interaction: session %q is not active (status=%q): cannot resume safely", sessionID, fr.Result.Payload.Session.Status)
			}
			return fr.Result.Payload.Session.ID, nil
		default:
			continue // events and unrelated frames are not this response
		}
	}
}

// SendLine sends one terminal line as a message Event through the Interaction
// Session and returns the Doll's reply. A Core-reported error yields
// kind=ErrCore with a displayable error; a failed connection yields
// kind=ErrTransport with the underlying error.
func SendLine(ctx context.Context, that Session, sessionID, dollID, line string) (string, SendErrorKind, error) {
	msgID := "evt_" + uuid.NewString()
	message := core5.NewDollMessage(msgID, dollID, line)
	it := core5.Interaction{
		Version:   core5.SessionControlVersion,
		Type:      core5.TypeInteraction,
		SessionID: sessionID,
		Event:     message,
	}
	if err := that.Write(ctx, it); err != nil {
		return "", ErrTransport, err
	}
	return awaitReply(ctx, that, msgID)
}

// CloseSession closes the Interaction Session and awaits the close result.
// A Close on an already-closed or unreachable session is surfaced as an error
// (the caller decides whether that is fatal).
func CloseSession(ctx context.Context, that Session, sessionID string) error {
	requestID := "sc_" + uuid.NewString()
	req := core5.SessionRequest{
		Version: core5.SessionControlVersion,
		Type:    core5.TypeClose,
		ID:      requestID,
		Payload: core5.SessionRequestPayload{
			SessionID: sessionID,
		},
	}
	if err := that.Write(ctx, req); err != nil {
		return fmt.Errorf("body: interaction: session.close: %w", err)
	}
	for {
		msg, err := that.Read(ctx)
		if err != nil {
			return fmt.Errorf("body: interaction: await session.close result: %w", err)
		}
		fr := decodeInbound(msg)
		switch fr.Kind {
		case "result":
			if fr.Result.CorrelationID != requestID {
				continue
			}
			if fr.Result.Payload.Status != core5.StatusOK {
				return sessionControlError(fr.Result.Payload.Error)
			}
			return nil
		default:
			continue
		}
	}
}

// chat carries the state of one persistent Core Interaction conversation
// across transport reconnects. sessionID (sid) is durable Core state owned by
// this Body; it is preserved here in memory for the lifetime of the process so
// a reconnect resumes the SAME session rather than creating a replacement. It
// is never written to disk by the Body.
type chat struct {
	dialer       Dialer
	dollID       string
	reconnect    time.Duration // base backoff for transient dial failures
	maxReconnect time.Duration // backoff ceiling
	live         Session       // current authenticated transport
	connected    bool          // whether live is a valid, resumed transport
	sid          string        // Core Interaction Session id; "" until a create succeeds
}

// Reconnect backoff mirrors body's recovery parameters (recovery.go). They are
// declared here rather than imported from body because those internal helpers
// are not exported across packages; the connection/auth machinery itself is
// still reused via the Dialer, and permanent-failure classification via
// body.IsPermanent.
const (
	reconnectInitialDelay = 500 * time.Millisecond
	reconnectMaxDelay     = 30 * time.Second
	// closeAfterDisconnectDeadline is the overall time budget for the
	// disconnected-EOF cleanup attempt. If Core stays unreachable beyond
	// this deadline, the cleanup returns an explicit error identifying the
	// session that could not be closed.
	closeAfterDisconnectDeadline = 5 * time.Second
)

// nextDelay reproduces body's nextBackoff: double the delay, saturating at max
// and guarding against duration overflow.
func nextDelay(cur, max time.Duration) time.Duration {
	next := cur * 2
	if next <= cur || next > max {
		return max
	}
	return next
}

// waitFor is a cancellation-aware sleep: a cancelled ctx returns immediately
// with ctx.Err() instead of finishing the delay (mirrors body.waitBackoff).
func waitFor(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// ensureResumed returns the conversation to a live, authenticated, resumed
// transport after a transport drop. It uses SelectSessionWithRetry to
// re-dial via the Dialer (which performs a fresh Body Authentication v1
// and re-advertises capabilities), retrying transient dial failures with
// bounded exponential backoff. Once connected it re-selects the existing
// Core Interaction Session by id and verifies it is still active and owned
// by this Body before returning. A missing, foreign, closed, or revoked
// session, or a permanent authentication failure, returns an error so the
// conversation fails explicitly and never silently creates a replacement.
//
// Transport failures during session.select are retried with fresh authentication
// and bounded backoff. Explicit Core rejections (session_unavailable, closed,
// revoked, non-active status) fail closed immediately — never retried.
// SelectSessionWithRetry handles OnReconnecting; this function handles
// OnResumed and OnPermanentFailure after verifying session ID continuity.
func ensureResumed(ctx context.Context, c *chat, reporter StatusReporter) error {
	if c.connected {
		return nil
	}
	if err := resumeTransport(ctx, c, reporter); err != nil {
		return err
	}
	reporter.OnResumed(c.sid)
	return nil
}

// resumeTransport installs a verified replacement. Its caller reports the
// resume only once it has taken ownership of the new transport.
func resumeTransport(ctx context.Context, c *chat, reporter StatusReporter) error {
	// SelectSessionWithRetry handles dialing, select, and retry logic
	// including OnReconnecting on each attempt. Returns resumed session ID,
	// the authenticated session, and error (wrapped in PermanentError for
	// permanent failures).
	resumed, sess, serr := SelectSessionWithRetry(ctx, c.dialer, c.sid, c.reconnect, c.maxReconnect, reporter)
	if serr != nil {
		// Check for permanent failure (wrapped by SelectSessionWithRetry)
		if IsPermanentError(serr) {
			var pe *PermanentError
			errors.As(serr, &pe)
			reporter.OnPermanentFailure(pe.Err.Error())
			return fmt.Errorf("body: interaction: %w", pe.Err)
		}
		// Transport failure - will be retried by SelectSessionWithRetry
		return fmt.Errorf("body: interaction: cannot resume session: %w", serr)
	}
	// Verify session ID matches before emitting OnResumed
	if resumed != c.sid {
		_ = sess.Close()
		return fmt.Errorf("body: interaction: session.select returned %q, want %q", resumed, c.sid)
	}
	c.live = sess
	c.connected = true
	return nil
}

// SelectSessionWithRetry performs session.select with retry logic that
// distinguishes transient transport failures from explicit Core rejections.
//   - Transient transport errors (dial/read/write failures) are retried with
//     fresh authentication and bounded exponential backoff.
//   - Explicit Core rejections (session_unavailable, session not active,
//     foreign/closed/revoked) fail closed immediately and are never retried.
//   - Permanent authentication failures (IsPermanent) fail closed immediately.
//
// The reporter receives OnReconnecting at each dial attempt. OnResumed and
// OnPermanentFailure are NOT emitted here; the caller verifies the returned
// session ID matches the requested ID before emitting OnResumed, and emits
// OnPermanentFailure exactly once based on the error classification.
// Returns the selected session ID and the authenticated Session (caller owns it).
func SelectSessionWithRetry(ctx context.Context, dialer Dialer, sessionID string, initialBackoff, maxBackoff time.Duration, reporter StatusReporter) (string, Session, error) {
	backoff := initialBackoff
	for {
		if err := ctx.Err(); err != nil {
			return "", Session{}, err
		}
		reporter.OnReconnecting()
		sess, err := dialer(ctx)
		if err != nil {
			// Dial failure: classify as permanent vs transient
			if body.IsPermanent(err) {
				return "", Session{}, &PermanentError{Err: fmt.Errorf("permanent auth failure: %w", err)}
			}
			// Transient dial failure - retry with backoff
			if ctx.Err() != nil {
				return "", Session{}, ctx.Err()
			}
			if werr := waitFor(ctx, backoff); werr != nil {
				return "", Session{}, werr
			}
			backoff = nextDelay(backoff, maxBackoff)
			continue
		}
		// Dial succeeded, now attempt session.select
		resumed, serr := SelectSession(ctx, sess, "sc_"+uuid.NewString(), sessionID)
		if serr == nil {
			// Success - return session ID and session; caller verifies ID match and emits OnResumed
			return resumed, sess, nil
		}
		_ = sess.Close()
		// Check if this is a permanent Core rejection (never retry)
		var sessionErr *SessionError
		if errors.As(serr, &sessionErr) {
			switch sessionErr.Code {
			case core5.ErrorSessionUnavailable:
				// Explicit Core rejection - session unavailable, closed, revoked, foreign
				return "", Session{}, &PermanentError{Err: fmt.Errorf("session unavailable: %w", serr)}
			case core5.ErrorInternal, core5.ErrorInvalidRequest:
				// Other explicit Core errors - fail closed
				return "", Session{}, &PermanentError{Err: fmt.Errorf("session.select rejected: %w", serr)}
			}
		}
		// Check for non-active status in the error message
		if strings.Contains(serr.Error(), "not active") {
			return "", Session{}, &PermanentError{Err: fmt.Errorf("session not active: %w", serr)}
		}
		// Transport failure during session.select - retry with fresh auth
		if ctx.Err() != nil {
			return "", Session{}, ctx.Err()
		}
		if werr := waitFor(ctx, backoff); werr != nil {
			return "", Session{}, werr
		}
		backoff = nextDelay(backoff, maxBackoff)
	}
}

// PermanentError marks an error as a permanent (non-retryable) failure
// that should trigger OnPermanentFailure exactly once by the caller.
type PermanentError struct {
	Err error
}

func (e *PermanentError) Error() string {
	return e.Err.Error()
}

func (e *PermanentError) Unwrap() error {
	return e.Err
}

// IsPermanentError checks if an error is a PermanentError (or wraps one).
func IsPermanentError(err error) bool {
	var pe *PermanentError
	return errors.As(err, &pe)
}

// SessionError wraps a Core session control error code for typed checking.
type SessionError struct {
	Code    core5.ErrorCode
	Message string
}

func (e *SessionError) Error() string {
	return fmt.Sprintf("session error: code=%s message=%s", e.Code, e.Message)
}

// sessionControlError converts a Core session control error payload into a
// typed SessionError for programmatic checking.
func sessionControlError(err *core5.SessionError) error {
	if err == nil {
		return fmt.Errorf("body: interaction: session control error (no detail)")
	}
	return &SessionError{Code: err.Code, Message: err.Message}
}

// RunConversation opens a real Interaction Session, runs the interactive
// terminal against it (each line sent as an interaction, each Doll response
// displayed), and closes the session cleanly on a normal end. It preserves the
// session across temporary transport disconnects: on a drop it reconnects and
// re-authenticates, re-selects the same session id, and resumes — so the human
// continues the same conversation. If the session is reported closed/revoked/
// unavailable or a reconnect fails permanently, the conversation ends with an
// explicit error and never creates a replacement session.
//
// A StatusReporter receives connection status transitions for UX display.
// Diagnostics go to stderr; Doll conversation goes to stdout. Pass NopReporter
// to silence status events.
func RunConversation(ctx context.Context, dialer Dialer, dollID string, in io.Reader, out io.Writer, reporter StatusReporter) (*terminal.Result, error) {
	if reporter == nil {
		reporter = NopReporter{}
	}
	c := &chat{
		dialer:       dialer,
		dollID:       dollID,
		reconnect:    reconnectInitialDelay,
		maxReconnect: reconnectMaxDelay,
	}

	// First connection establishes the Interaction Session. A failure here is
	// surfaced immediately (there is no prior session to resume yet), matching
	// the pre-M11.2 single-attempt connect behavior.
	sess, err := dialer(ctx)
	if err != nil {
		return nil, fmt.Errorf("body: interaction: connect: %w", err)
	}
	sid, oerr := OpenSession(ctx, sess, "sc_"+uuid.NewString())
	if oerr != nil {
		_ = sess.Close()
		return nil, oerr
	}
	c.live = sess
	c.connected = true
	c.sid = sid

	// Report initial connection with session ID
	reporter.OnConnected(sid)

	childCtx, childCancel := context.WithCancel(ctx)
	defer childCancel()

	var liveCancel context.CancelFunc
	closeLive := func() {
		if c.connected {
			_ = c.live.Close()
			c.connected = false
		}
		if liveCancel != nil {
			liveCancel()
			liveCancel = nil
		}
	}
	defer closeLive()
	disconnect := func() {
		if c.connected {
			closeLive()
			reporter.OnDisconnected()
		}
	}
	checkDisconnect := func() {
		select {
		case <-c.live.Done:
			disconnect()
		default:
		}
	}

	// Idle recovery owns c and the reporter until done closes. The terminal
	// can still observe EOF without racing the dial, select, or worker joins.
	type idleResume struct {
		done   chan struct{}
		cancel context.CancelFunc
		err    error
	}
	var pending *idleResume
	finishIdle := func(adopt bool) error {
		<-pending.done
		err := pending.err
		if err == nil && adopt {
			// The dialer's context also powers the live transport. Keep it
			// alive until disconnect or conversation shutdown, not just select.
			liveCancel = pending.cancel
			reporter.OnResumed(c.sid)
		} else {
			pending.cancel()
			// On abandonment, a select racing cancellation may still have
			// installed a transport. Join it before dialing cleanup.
			closeLive()
		}
		pending = nil
		return err
	}
	// fatalSlot owns the error storage that the per-line closure writes
	// through fatal. It is read only after Run returns, so it stays within
	// RunConversation's frame for the whole synchronous Run.
	var fatalSlot error
	var fatal *error = &fatalSlot

	fn := func(line string, n int) string {
		// A dropped conversation is reconnected and its session resumed before
		// the next input is sent. Join an existing recovery instead of dialing
		// a second transport. A failure here is fatal (fail closed).
		var rerr error
		if pending != nil {
			rerr = finishIdle(true)
		}
		if rerr == nil {
			checkDisconnect()
			rerr = ensureResumed(childCtx, c, reporter)
		}
		if rerr != nil {
			*fatal = rerr
			childCancel()
			return "! " + errorText(rerr)
		}
		reply, kind, err := SendLine(childCtx, c.live, c.sid, dollID, line)
		switch kind {
		case ErrCore:
			return "! " + errorText(err)
		case ErrTransport:
			// The request may or may not have reached Core; its outcome is
			// unknown. Do not resend it (duplication) and do not assume it
			// succeeded. Drop the transport; the next input reconnects and
			// resumes the same session.
			disconnect()
			return "! connection interrupted; outcome unknown — reconnect and re-send if it did not land"
		default:
			return reply
		}
	}

	tm := terminal.New(in, out, fn)
	res, rerr := tm.RunWithWakeup(childCtx, func() <-chan struct{} {
		if pending != nil {
			return pending.done
		}
		return c.live.Done
	}, func() error {
		if pending != nil {
			return finishIdle(true)
		}
		disconnect()
		resumeCtx, cancel := context.WithCancel(childCtx)
		attempt := &idleResume{done: make(chan struct{}), cancel: cancel}
		pending = attempt
		go func() {
			attempt.err = resumeTransport(resumeCtx, c, reporter)
			close(attempt.done)
		}()
		return nil
	})
	eof := rerr == nil && res != nil && res.EndedBy == terminal.EndEOF
	// Charge the time spent stopping a pending reconnect to the EOF budget.
	deadline := time.Now().Add(closeAfterDisconnectDeadline)
	if pending != nil {
		select {
		case <-pending.done:
			// Reuse a completed transport for clean EOF when possible.
			if err := finishIdle(eof); rerr == nil {
				rerr = err
			}
		default:
			pending.cancel()
			_ = finishIdle(false)
		}
	}
	if *fatal != nil {
		return res, *fatal
	}
	if rerr != nil {
		return res, rerr
	}
	// A transport disconnect never closes the durable Interaction Session.
	// Only genuine EOF attempts a clean close, reconnecting with a bounded
	// budget if there is no live transport.
	if eof {
		checkDisconnect()
		if c.connected {
			// We're still connected — clean close is straightforward.
			if err := CloseSession(ctx, c.live, c.sid); err != nil {
				return res, fmt.Errorf("body: interaction: close session: %w", err)
			}
		} else {
			// EOF arrived after a transport disconnect. The Core session is
			// still active; we must attempt a bounded reconnect to close it
			// properly rather than silently leaving it open. If reconnect
			// fails permanently, return an explicit error indicating the
			// session remains open on Core.
			if cerr := closeSessionAfterDisconnect(ctx, c.dialer, c.sid, c.reconnect, c.maxReconnect, deadline, reporter); cerr != nil {
				return res, fmt.Errorf("body: interaction: session %q still active on Core (clean close failed): %w", c.sid, cerr)
			}
		}
	}
	return res, nil
}

// awaitReply reads frames until the response correlated with msgID arrives.
func awaitReply(ctx context.Context, that Session, msgID string) (string, SendErrorKind, error) {
	for {
		msg, err := that.Read(ctx)
		if err != nil {
			return "", ErrTransport, err
		}
		fr := decodeInbound(msg)
		switch fr.Kind {
		case "event":
			e := fr.Event
			// Require the event to be the response correlated with this send.
			// Events with a different or absent correlation_id (unsolicited
			// pushes, another session's events) are not this reply and are
			// skipped rather than mistaken for the Doll's response.
			if e.CorrelationID != msgID {
				continue
			}
			switch e.Type {
			case "message":
				text, merr := eventMessageText(e.Payload)
				if merr != nil {
					return "", ErrCore, fmt.Errorf("body: interaction: %w", merr)
				}
				return text, ErrNone, nil
			case "system":
				stext, serr := eventSystemText(e.Payload)
				if serr != nil {
					return "", ErrCore, fmt.Errorf("body: interaction: %w", serr)
				}
				return "", ErrCore, fmt.Errorf("%s", stext)
			default:
				continue
			}
		case "result":
			// An unexpected session-control result mid-interaction is ignored.
			continue
		default:
			continue
		}
	}
}

// eventMessageText extracts the chat text from a message Event payload,
// mirroring Core's interactionMessageText (typed MessagePayload, raw-map
// fallback).
func eventMessageText(payload any) (string, error) {
	switch p := payload.(type) {
	case core5.MessagePayload:
		return p.Text, nil
	case map[string]any:
		if v, ok := p["text"].(string); ok {
			return v, nil
		}
		return "", fmt.Errorf("response payload has no text")
	default:
		return "", fmt.Errorf("unexpected response payload")
	}
}

// eventSystemText extracts the message text from a system Event payload (Core
// reports errors as Event:"error", Data:message).
func eventSystemText(payload any) (string, error) {
	switch p := payload.(type) {
	case core5.SystemPayload:
		if v, ok := p.Data.(string); ok {
			return v, nil
		}
		return "", fmt.Errorf("system payload has no data")
	case map[string]any:
		if v, ok := p["data"].(string); ok {
			return v, nil
		}
		return "", fmt.Errorf("system payload has no data")
	default:
		return "", fmt.Errorf("unexpected system payload")
	}
}

// ---- framing helpers ----

// inbound is a discriminated view of a decoded inbound frame.
type inbound struct {
	Kind   string
	Result *core5.SessionResponse
	Event  *core5.Event
}

// decodeInbound parses an inbound JSON frame enough to identify whether it is
// a session control result or an event. Malformed frames decode as
// Kind="unknown" and are ignored by callers, mirroring Core's resilience on
// the wire.
func decodeInbound(msg []byte) inbound {
	var env struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(msg, &env); err != nil {
		return inbound{Kind: "unknown"}
	}
	switch env.Type {
	case string(core5.TypeResult):
		var r core5.SessionResponse
		if err := json.Unmarshal(msg, &r); err != nil {
			return inbound{Kind: "unknown"}
		}
		return inbound{Kind: "result", Result: &r}
	default:
		var e core5.Event
		if err := json.Unmarshal(msg, &e); err != nil {
			return inbound{Kind: "unknown"}
		}
		return inbound{Kind: "event", Event: &e}
	}
}

// closeSessionAfterDisconnect attempts to close a Core Interaction Session
// after a transport disconnect caused the conversation to end with EOF while
// disconnected. It performs a bounded reconnect with fresh authentication and
// retries transient transport failures up to the given deadline, but fails
// closed on explicit Core rejections (session_unavailable, closed, revoked) or
// permanent authentication failures. Returns nil if the session was closed
// successfully, or an error if the session remains active on Core or the
// deadline was exceeded.
//
// The deadline applies end-to-end to all blocking operations: dialing,
// session.select, session.close, and backoff waits. A single derived context
// ensures the wall-clock budget governs the entire cleanup attempt.
//
// The reporter receives status transitions during cleanup: OnReconnecting at
// each dial attempt, OnResumed on successful select, and OnPermanentFailure
// on explicit Core rejection.
func closeSessionAfterDisconnect(ctx context.Context, dialer Dialer, sessionID string, initialBackoff, maxBackoff time.Duration, deadline time.Time, reporter StatusReporter) error {
	// Create a single deadline-aware context that governs ALL blocking
	// operations in this cleanup attempt: dial, session.select, session.close,
	// and backoff sleeps. This ensures the deadline applies end-to-end.
	var closeCtx context.Context
	var cancel context.CancelFunc
	if !deadline.IsZero() {
		closeCtx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	} else {
		closeCtx = ctx
	}

	backoff := initialBackoff
	for {
		// Explicit deadline check for early exit with clear error message
		// (covers the case where deadline is set but context hasn't fired yet,
		// and ensures we return our custom error with session ID before
		// closeCtx.Err() returns the raw "context deadline exceeded")
		if !deadline.IsZero() && time.Now().After(deadline) {
			return fmt.Errorf("body: interaction: close session deadline exceeded (session %q still active on Core)", sessionID)
		}
		if err := closeCtx.Err(); err != nil {
			// If context is cancelled but our explicit deadline hasn't fired yet,
			// it's an external cancellation - propagate it.
			// If our deadline already fired, the check above would have caught it.
			return err
		}
		reporter.OnReconnecting()
		sess, err := dialer(closeCtx)
		if err != nil {
			if body.IsPermanent(err) {
				reporter.OnPermanentFailure(fmt.Sprintf("permanent dial failure while closing session: %v", err))
				return fmt.Errorf("body: interaction: permanent dial failure while closing session: %w", err)
			}
			// Check deadline first - if our deadline fired during dial,
			// return custom error with session ID rather than raw ctx.Err()
			if !deadline.IsZero() && time.Now().After(deadline) {
				return fmt.Errorf("body: interaction: close session deadline exceeded (session %q still active on Core)", sessionID)
			}
			if closeCtx.Err() != nil {
				return closeCtx.Err()
			}
			if werr := waitFor(closeCtx, backoff); werr != nil {
				return werr
			}
			backoff = nextDelay(backoff, maxBackoff)
			continue
		}
		// Dial succeeded. First, select the session to verify it's still
		// active and owned by this Body before attempting to close it.
		// This matches the pattern used in ensureResumed/SelectSessionWithRetry.
		resumed, serr := SelectSession(closeCtx, sess, "sc_"+uuid.NewString(), sessionID)
		if serr != nil {
			_ = sess.Close()
			// Check if this is a permanent Core rejection (never retry)
			var sessionErr *SessionError
			if errors.As(serr, &sessionErr) {
				switch sessionErr.Code {
				case core5.ErrorSessionUnavailable:
					reporter.OnPermanentFailure(fmt.Sprintf("session unavailable on close: %v", serr))
					return fmt.Errorf("body: interaction: session unavailable on close: %w", serr)
				case core5.ErrorInternal, core5.ErrorInvalidRequest:
					reporter.OnPermanentFailure(fmt.Sprintf("session.select rejected on close: %v", serr))
					return fmt.Errorf("body: interaction: session.select rejected on close: %w", serr)
				}
			}
			if strings.Contains(serr.Error(), "not active") {
				reporter.OnPermanentFailure(fmt.Sprintf("session not active on close: %v", serr))
				return fmt.Errorf("body: interaction: session not active on close: %w", serr)
			}
			// Transport failure - retry with fresh auth
			// Check deadline first - if our deadline fired, return custom error
			if !deadline.IsZero() && time.Now().After(deadline) {
				return fmt.Errorf("body: interaction: close session deadline exceeded (session %q still active on Core)", sessionID)
			}
			if closeCtx.Err() != nil {
				return closeCtx.Err()
			}
			if werr := waitFor(closeCtx, backoff); werr != nil {
				return werr
			}
			backoff = nextDelay(backoff, maxBackoff)
			continue
		}
		if resumed != sessionID {
			_ = sess.Close()
			return fmt.Errorf("body: interaction: session.select returned %q, want %q", resumed, sessionID)
		}
		reporter.OnResumed(resumed)
		// Session selected successfully, now attempt session.close
		if err := CloseSession(closeCtx, sess, sessionID); err != nil {
			_ = sess.Close()
			// Check if this is a permanent Core rejection
			var sessionErr *SessionError
			if errors.As(err, &sessionErr) {
				switch sessionErr.Code {
				case core5.ErrorSessionUnavailable:
					reporter.OnPermanentFailure(fmt.Sprintf("session unavailable on close: %v", err))
					return fmt.Errorf("body: interaction: session unavailable on close: %w", err)
				case core5.ErrorInternal, core5.ErrorInvalidRequest:
					reporter.OnPermanentFailure(fmt.Sprintf("session.close rejected: %v", err))
					return fmt.Errorf("body: interaction: session.close rejected: %w", err)
				}
			}
			if strings.Contains(err.Error(), "not active") {
				reporter.OnPermanentFailure(fmt.Sprintf("session not active on close: %v", err))
				return fmt.Errorf("body: interaction: session not active on close: %w", err)
			}
			// Transport failure - retry
			// Check deadline first - if our deadline fired, return custom error
			if !deadline.IsZero() && time.Now().After(deadline) {
				return fmt.Errorf("body: interaction: close session deadline exceeded (session %q still active on Core)", sessionID)
			}
			if closeCtx.Err() != nil {
				return closeCtx.Err()
			}
			if werr := waitFor(closeCtx, backoff); werr != nil {
				return werr
			}
			backoff = nextDelay(backoff, maxBackoff)
			continue
		}
		// Successfully closed
		_ = sess.Close()
		return nil
	}
}

// errorText formats an error as a displayable string.
func errorText(err error) string {
	return fmt.Sprintf("%v", err)
}

package interaction

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/body"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/link/core5"
	"github.com/google/uuid"
)

type ChatOperation uint8

const (
	ChatAttach ChatOperation = iota
	ChatSend
	ChatClose
	ChatNew
)

// ErrResumeUnavailable means Core refused the saved conversation. Only this
// blocked state permits an explicit replacement; an unconfirmed create does not.
var ErrResumeUnavailable = errors.New("cannot resume conversation")

// ChatRequest belongs to a local attachment, but a submitted operation belongs
// to the daemon. Reply must be buffered (one result); callers may detach without
// waiting for it. The daemon never replays a submitted command on a new link.
type ChatRequest struct {
	Operation ChatOperation
	Line      string
	Reply     chan<- ChatResponse
}

type ChatResponse struct {
	SessionID string
	Text      string
	Err       error
}

// DaemonSessionState supplies the last confirmed ID and, when set, records
// confirmed transitions before exposing them to local chat. Persist receives
// an empty next ID only when Core confirms closing the previous ID.
type DaemonSessionState struct {
	ID      string
	Persist func(previous, next string) error
}

// ServeDaemonChat owns the sole authenticated link and the current Core SID.
// It connects before any terminal attaches, reconnects while detached, and
// never closes the conversation on a local hangup or daemon shutdown.
func ServeDaemonChat(ctx context.Context, dial Dialer, doll string, requests <-chan ChatRequest, state DaemonSessionState) error {
	c := daemonChat{sid: state.ID, persist: state.Persist}
	backoff := reconnectInitialDelay
	for ctx.Err() == nil {
		live, err := dial(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if body.IsPermanent(err) {
				return err
			}
		} else {
			stop, ready := c.serveLink(ctx, live, doll, requests)
			if stop {
				return nil
			}
			if ready {
				backoff = reconnectInitialDelay
			}
		}
		if waitFor(ctx, backoff) != nil {
			break
		}
		backoff = nextDelay(backoff, reconnectMaxDelay)
	}
	return nil
}

type daemonChat struct {
	sid     string
	blocked error
	pending *daemonMutation
	persist func(previous, next string) error
}

// The local wait can end before Core's mutation does. Keep the correlation
// and target until a definitive result, without replaying the request.
type daemonMutation struct {
	request core5.SessionRequest
	err     error
}

func (c *daemonChat) serveLink(ctx context.Context, live Session, doll string, requests <-chan ChatRequest) (stop, ready bool) {
	defer c.finishLink(live)
	// While a mutation is unresolved, even a select refusal must not enable
	// /new: a pending close might be why the saved SID is unavailable.
	if c.sid != "" && c.blocked == nil && c.pending == nil {
		opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		sid, err := SelectSession(opCtx, live, "sc_"+uuid.NewString(), c.sid)
		cancel()
		if err != nil {
			// Explicit refusal is a chat failure, not an execution failure. Do not
			// replace the missing/revoked session; leave this authenticated link up.
			var sessionErr *SessionError
			if !errors.As(err, &sessionErr) && !strings.Contains(err.Error(), "not active") {
				return false, false
			}
			if sessionErr != nil && sessionErr.Code == core5.ErrorSessionUnavailable {
				c.blocked = fmt.Errorf("%w %q: %w", ErrResumeUnavailable, c.sid, err)
			} else {
				c.blocked = fmt.Errorf("cannot resume conversation %q: %w", c.sid, err)
			}
		} else if sid != c.sid {
			// A mismatched success is not an explicit refusal. Fail closed.
			c.blocked = fmt.Errorf("session.select returned %q, want %q", sid, c.sid)
		}
	}
	for {
		// Prefer loss of this transport over accepting a new local operation.
		select {
		case <-live.Done:
			return false, true
		default:
		}
		select {
		case <-ctx.Done():
			return true, true
		case <-live.Done:
			return false, true
		case frame, ok := <-live.IdleFrames:
			if ok {
				c.acceptMutationResult(frame)
			} else {
				live.IdleFrames = nil
			}
		case req, ok := <-requests:
			if !ok {
				return true, true
			}
			res, drop := c.handle(ctx, live, doll, req)
			req.Reply <- res // buffered by contract; detaching never blocks the daemon
			if drop {
				return false, true
			}
		}
	}
}

func (c *daemonChat) finishLink(live Session) {
	// Join the Core5 workers before dialing a replacement. A definitive
	// result already queued by the old reader survives disconnect, even if
	// the Done signal beat it to the daemon's select.
	_ = live.Close()
	for c.pending != nil {
		select {
		case frame, ok := <-live.IdleFrames:
			if !ok {
				return
			}
			c.acceptMutationResult(frame)
		default:
			return
		}
	}
}

func (c *daemonChat) handle(ctx context.Context, live Session, doll string, req ChatRequest) (ChatResponse, bool) {
	if c.pending != nil {
		return ChatResponse{Err: c.pending.err}, false
	}
	if req.Operation == ChatNew && c.blocked == nil {
		return ChatResponse{Err: errors.New("/new is only available when Core refuses to resume a conversation")}, false
	}
	if c.blocked != nil && !(req.Operation == ChatNew && errors.Is(c.blocked, ErrResumeUnavailable)) {
		return ChatResponse{Err: c.blocked}, false
	}
	timeout := 10 * time.Second
	if req.Operation == ChatSend {
		timeout = 2 * time.Minute
	}
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	switch req.Operation {
	case ChatAttach, ChatNew:
		if req.Operation == ChatAttach && c.sid != "" {
			return ChatResponse{SessionID: c.sid}, false
		}
		return c.mutate(opCtx, live, core5.TypeCreate, "")
	case ChatSend:
		if c.sid == "" {
			return ChatResponse{Err: errors.New("no open conversation")}, false
		}
		text, kind, err := SendLine(opCtx, live, c.sid, doll, req.Line)
		return ChatResponse{Text: text, Err: err}, kind == ErrTransport && !errors.Is(err, context.DeadlineExceeded)
	case ChatClose:
		if c.sid == "" {
			return ChatResponse{Err: errors.New("no open conversation")}, false
		}
		return c.mutate(opCtx, live, core5.TypeClose, c.sid)
	default:
		return ChatResponse{Err: errors.New("unknown chat operation")}, false
	}
}

func (c *daemonChat) mutate(ctx context.Context, live Session, kind core5.MessageType, target string) (ChatResponse, bool) {
	request := core5.SessionRequest{
		Version: core5.SessionControlVersion,
		Type:    kind,
		ID:      "sc_" + uuid.NewString(),
		Payload: core5.SessionRequestPayload{SessionID: target},
	}
	c.pending = &daemonMutation{request: request}
	err := live.Write(ctx, request)
	for err == nil {
		var frame []byte
		frame, err = live.Read(ctx)
		if err == nil {
			if res, ok := c.acceptMutationResult(frame); ok {
				return res, false
			}
		}
	}
	if kind == core5.TypeClose {
		c.pending.err = fmt.Errorf("close of conversation %q not confirmed (request %s): %w", target, request.ID, err)
	} else {
		c.pending.err = fmt.Errorf("conversation creation was not confirmed (request %s): %w", request.ID, err)
	}
	return ChatResponse{Err: c.pending.err}, !errors.Is(err, context.DeadlineExceeded)
}

// Both the synchronous wait and the idle loop deliver results here. Only
// consuming a matching, definitive result releases the mutation guard.
func (c *daemonChat) acceptMutationResult(frame []byte) (ChatResponse, bool) {
	if c.pending == nil {
		return ChatResponse{}, false
	}
	req := c.pending.request
	r := decodeInbound(frame).Result
	if r == nil || r.Version != req.Version || r.CorrelationID != req.ID || r.Payload.Operation != req.Type {
		return ChatResponse{}, false
	}
	if r.Payload.Status == core5.StatusError && r.Payload.Error != nil {
		c.pending = nil
		return ChatResponse{Err: sessionControlError(r.Payload.Error)}, true
	}
	if r.Payload.Status != core5.StatusOK || r.Payload.Session == nil || r.Payload.Session.ID == "" {
		return ChatResponse{}, false
	}
	sid := r.Payload.Session.ID
	switch req.Type {
	case core5.TypeCreate:
		if sid == c.sid || r.Payload.Session.Status != "active" {
			return ChatResponse{}, false
		}
		return c.confirmMutation(sid, sid), true
	case core5.TypeClose:
		if sid != req.Payload.SessionID || sid != c.sid || r.Payload.Session.Status != "closed" {
			return ChatResponse{}, false
		}
		return c.confirmMutation(sid, ""), true
	}
	return ChatResponse{}, false
}

func (c *daemonChat) confirmMutation(resultID, nextID string) ChatResponse {
	previous := c.sid
	c.sid, c.blocked = nextID, nil
	c.pending = nil
	if c.persist != nil {
		if err := c.persist(previous, nextID); err != nil {
			// Core already acted. Do not retry the wire request or let chat
			// mutate state again without a usable local record. Execution
			// keeps sharing this authenticated connection.
			c.blocked = fmt.Errorf("Core confirmed the change, but local chat state could not be saved: %w", err)
			return ChatResponse{Err: c.blocked}
		}
	}
	return ChatResponse{SessionID: resultID}
}

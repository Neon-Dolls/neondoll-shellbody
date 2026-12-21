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

// ServeDaemonChat owns the sole authenticated link and the current Core SID.
// It connects before any terminal attaches, reconnects while detached, and
// never closes the conversation on a local hangup or daemon shutdown.
func ServeDaemonChat(ctx context.Context, dial Dialer, doll string, requests <-chan ChatRequest) error {
	var c daemonChat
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
			// This joins the Core5 execution workers before a replacement can dial.
			_ = live.Close()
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
}

func (c *daemonChat) serveLink(ctx context.Context, live Session, doll string, requests <-chan ChatRequest) (stop, ready bool) {
	if c.sid != "" && c.blocked == nil {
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
		case <-live.IdleFrames:
			// No in-flight request: no valid correlated response to deliver.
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

func (c *daemonChat) handle(ctx context.Context, live Session, doll string, req ChatRequest) (ChatResponse, bool) {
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
		return c.open(opCtx, live)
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
		if err := CloseSession(opCtx, live, c.sid); err != nil {
			var rejection *SessionError
			return ChatResponse{Err: fmt.Errorf("close of conversation %q not confirmed: %w", c.sid, err)},
				!errors.As(err, &rejection) && !errors.Is(err, context.DeadlineExceeded)
		}
		sid := c.sid
		c.sid = ""
		return ChatResponse{SessionID: sid}, false
	default:
		return ChatResponse{Err: errors.New("unknown chat operation")}, false
	}
}

func (c *daemonChat) open(ctx context.Context, live Session) (ChatResponse, bool) {
	sid, err := OpenSession(ctx, live, "sc_"+uuid.NewString())
	if err == nil && (sid == "" || sid == c.sid) {
		err = fmt.Errorf("Core did not return a fresh session ID: %q", sid)
	}
	if err != nil {
		var rejection *SessionError
		if errors.As(err, &rejection) {
			return ChatResponse{Err: err}, false
		}
		// The create might have succeeded. Disarm /new as well as normal
		// attach so neither a second command nor a reconnect replays it.
		c.blocked = fmt.Errorf("conversation creation was not confirmed: %w", err)
		return ChatResponse{Err: c.blocked}, !errors.Is(err, context.DeadlineExceeded)
	}
	c.sid, c.blocked = sid, nil
	return ChatResponse{SessionID: sid}, false
}

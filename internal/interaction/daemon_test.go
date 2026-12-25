package interaction

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/link/core5"
)

func TestDaemonChatKeepsSessionAcrossAttachmentsAndTransport(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first, second := newScripted(), newScripted()
	dropped := make(chan struct{})
	dials := make(chan struct{}, 2)
	var dialCount int
	dial := func(context.Context) (Session, error) {
		dialCount++
		var s Session
		if dialCount == 1 {
			s = first.session()
			s.Done = dropped
		} else {
			s = second.session()
		}
		dials <- struct{}{}
		return s, nil
	}
	reqs := make(chan ChatRequest)
	ended := make(chan error, 1)
	go func() { ended <- ServeDaemonChat(ctx, dial, "core", reqs, DaemonSessionState{}) }()
	defer func() {
		cancel()
		if err := <-ended; err != nil {
			t.Error(err)
		}
	}()
	call := func(op ChatOperation, line string) ChatResponse {
		t.Helper()
		reply := make(chan ChatResponse, 1)
		select {
		case reqs <- ChatRequest{Operation: op, Line: line, Reply: reply}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case r := <-reply:
			if r.Err != nil {
				t.Fatal(r.Err)
			}
			return r
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return ChatResponse{}
	}
	select {
	case <-first.written:
		t.Fatal("opened session before attach")
	default:
	}
	if got := call(ChatAttach, "").SessionID; got != "sess-1" {
		t.Fatal(got)
	}
	if got := call(ChatSend, "hello").Text; got != "echo: hello" {
		t.Fatal(got)
	}
	// Local detach means no session operation. Drop the transport in that gap.
	close(dropped)
	<-dials
	select {
	case <-dials:
	case <-ctx.Done():
		t.Fatal("did not reconnect detached")
	}
	if got := call(ChatAttach, "").SessionID; got != "sess-1" {
		t.Fatal(got)
	}
	if got := call(ChatSend, "again").Text; got != "echo: again" {
		t.Fatal(got)
	}
	call(ChatClose, "")
	cancel()
	if first.createCount != 1 || second.selectCount != 1 || second.createCount != 0 {
		t.Fatalf("create/select counts: %d/%d/%d", first.createCount, second.selectCount, second.createCount)
	}
}

func TestDaemonChatOnlyOffersReplacementOnSessionUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result func(string) []byte
		want   bool
	}{
		{"unavailable", func(id string) []byte { return errorResult(id, core5.TypeSelect) }, true},
		{"unrelated error", func(id string) []byte {
			return bytes.ReplaceAll(errorResult(id, core5.TypeSelect), []byte("session_unavailable"), []byte("handler_unavailable"))
		}, false},
		{"unexpected inactive SID", func(id string) []byte { return activeResult(id, "wrong", "closed") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat := daemonChat{sid: "saved"}
			var id string
			live := Session{
				Write: func(_ context.Context, v any) error { id = v.(core5.SessionRequest).ID; return nil },
				Read:  func(context.Context) ([]byte, error) { return tc.result(id), nil },
				Close: func() error { return nil },
			}
			reqs := make(chan ChatRequest)
			close(reqs)
			if stop, ready := chat.serveLink(t.Context(), live, "default", reqs); !stop || !ready {
				t.Fatalf("expected chat blocked without dropping link, stop=%v ready=%v", stop, ready)
			}
			if chat.blocked == nil || errors.Is(chat.blocked, ErrResumeUnavailable) != tc.want {
				t.Fatalf("blocked=%v, want replacement allowed=%v", chat.blocked, tc.want)
			}
		})
	}
}

func TestDaemonChatDoesNotReplayUnconfirmedReplacement(t *testing.T) {
	for _, failure := range []error{context.DeadlineExceeded, io.EOF} {
		t.Run(failure.Error(), func(t *testing.T) {
			chat := daemonChat{sid: "refused", blocked: ErrResumeUnavailable}
			writes := 0
			live := Session{
				Write: func(context.Context, any) error { writes++; return nil },
				Read:  func(context.Context) ([]byte, error) { return nil, failure },
			}
			response, drop := chat.handle(t.Context(), live, "default", ChatRequest{Operation: ChatNew})
			if !errors.Is(response.Err, failure) || drop != (failure == io.EOF) {
				t.Fatalf("unconfirmed create: response=%+v drop=%v", response, drop)
			}
			for _, op := range []ChatOperation{ChatAttach, ChatNew, ChatSend, ChatClose} {
				response, drop := chat.handle(t.Context(), live, "default", ChatRequest{Operation: op})
				if response.Err == nil || !strings.Contains(response.Err.Error(), "creation was not confirmed") || errors.Is(response.Err, ErrResumeUnavailable) || drop {
					t.Fatalf("operation %v after unconfirmed create: response=%+v drop=%v", op, response, drop)
				}
			}
			if writes != 1 || chat.sid != "refused" {
				t.Fatalf("writes=%d sid=%q, want one attempt and no replacement", writes, chat.sid)
			}
		})
	}
}

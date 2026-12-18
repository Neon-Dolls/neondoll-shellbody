package interaction

import (
	"context"
	"testing"
	"time"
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
	go func() { ended <- ServeDaemonChat(ctx, dial, "core", reqs) }()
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

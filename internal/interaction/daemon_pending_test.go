package interaction

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/link/core5"
)

// The fake Core sees each request at Write and delivers results through the
// same queue for Read and IdleFrames. The test controls when each result lands.
type daemonWire struct {
	requests chan core5.SessionRequest
	inbox    chan []byte
	done     chan struct{}
}

func newDaemonWire() *daemonWire {
	return &daemonWire{make(chan core5.SessionRequest, 8), make(chan []byte, 8), make(chan struct{})}
}

func (w *daemonWire) session() Session {
	return Session{
		Write: func(_ context.Context, frame any) error {
			w.requests <- frame.(core5.SessionRequest)
			return nil
		},
		Read: func(ctx context.Context) ([]byte, error) {
			select {
			case frame := <-w.inbox:
				return frame, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-w.done:
				return nil, io.EOF
			}
		},
		IdleFrames: w.inbox,
		Done:       w.done,
		Close:      func() error { return nil },
	}
}

func startDaemonTest(t *testing.T, dial Dialer, state DaemonSessionState) (call func(ChatOperation) <-chan ChatResponse, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	reqs := make(chan ChatRequest)
	done := make(chan error, 1)

	go func() { done <- ServeDaemonChat(ctx, dial, "default", reqs, state) }()
	stop = func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	call = func(op ChatOperation) <-chan ChatResponse {
		reply := make(chan ChatResponse, 1)
		reqs <- ChatRequest{Operation: op, Reply: reply}
		return reply
	}
	return call, stop
}

func closeResult(corr, sid string) []byte {
	result := core5.SessionResponse{
		Version:       core5.SessionControlVersion,
		Type:          core5.TypeResult,
		CorrelationID: corr,
		Payload: core5.SessionResponsePayload{
			Operation: core5.TypeClose,
			Status:    core5.StatusOK,
			Session:   &core5.Session{ID: sid, Status: "closed"},
		},
	}
	frame, _ := json.Marshal(result)
	return frame
}

func TestDaemonChatInstallsLateCreateWhileIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wire := newDaemonWire()
		var commits [][2]string
		call, stop := startDaemonTest(t, func(context.Context) (Session, error) { return wire.session(), nil }, captureSessionCommits(&commits))
		defer stop()

		opening := call(ChatAttach)
		create := <-wire.requests
		if create.Type != core5.TypeCreate || create.ID == "" {
			t.Fatalf("create request = %+v", create)
		}
		if res := <-opening; !errors.Is(res.Err, context.DeadlineExceeded) {
			t.Fatalf("create response = %+v, want timeout", res)
		}
		for _, op := range []ChatOperation{ChatAttach, ChatNew} {
			if res := <-call(op); !errors.Is(res.Err, context.DeadlineExceeded) {
				t.Fatalf("operation %v with unresolved create = %+v, want unconfirmed create", op, res)
			}
		}
		if len(wire.requests) != 0 {
			t.Fatalf("unexpected mutation while create unresolved: %+v", <-wire.requests)
		}
		assertSessionCommits(t, commits)
		wire.inbox <- okResult(create.ID, "late-sid")
		synctest.Wait() // let the daemon process the result with no local caller
		if res := <-call(ChatAttach); res.Err != nil || res.SessionID != "late-sid" {
			t.Fatalf("attach after late create = %+v, want late-sid", res)
		}
		assertSessionCommits(t, commits, [2]string{"", "late-sid"})
		select {
		case req := <-wire.requests:
			t.Fatalf("unexpected additional request %+v", req)
		default:
		}
	})
}

func TestDaemonChatAppliesLateCloseOnlyToItsSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wire := newDaemonWire()
		var commits [][2]string
		call, stop := startDaemonTest(t, func(context.Context) (Session, error) { return wire.session(), nil }, captureSessionCommits(&commits))
		defer stop()

		opening := call(ChatAttach)
		create := <-wire.requests
		if create.Type != core5.TypeCreate || create.ID == "" {
			t.Fatalf("create request = %+v", create)
		}
		wire.inbox <- okResult(create.ID, "first")
		if res := <-opening; res.Err != nil || res.SessionID != "first" {
			t.Fatalf("open = %+v, want first", res)
		}

		closing := call(ChatClose)
		closed := <-wire.requests
		if closed.Type != core5.TypeClose || closed.ID == "" || closed.Payload.SessionID != "first" {
			t.Fatalf("close request = %+v", closed)
		}
		if res := <-closing; !errors.Is(res.Err, context.DeadlineExceeded) {
			t.Fatalf("close response = %+v, want timeout", res)
		}
		wire.inbox <- closeResult(closed.ID, "wrong-session")
		synctest.Wait()
		if res := <-call(ChatAttach); !errors.Is(res.Err, context.DeadlineExceeded) {
			t.Fatalf("attach with unresolved close = %+v, want unconfirmed close", res)
		}
		if res := <-call(ChatClose); !errors.Is(res.Err, context.DeadlineExceeded) {
			t.Fatalf("repeated close while unresolved = %+v, want unconfirmed close", res)
		}
		if len(wire.requests) != 0 {
			t.Fatalf("unexpected mutation while close unresolved: %+v", <-wire.requests)
		}

		assertSessionCommits(t, commits, [2]string{"", "first"})
		wire.inbox <- closeResult(closed.ID, "first")
		synctest.Wait()
		reopening := call(ChatAttach)
		synctest.Wait()
		if len(wire.requests) == 0 {
			t.Fatalf("reattachment did not submit a create after the late close: %+v", <-reopening)
		}
		next := <-wire.requests
		if next.Type != core5.TypeCreate || next.ID == create.ID || next.ID == closed.ID {
			t.Fatalf("next create request = %+v", next)
		}
		// Already-completed results interleaved with a wait are not the
		// outstanding result, even if they arrive before it on the same link.
		wire.inbox <- okResult(create.ID, "first")
		wire.inbox <- closeResult(closed.ID, "first")
		wire.inbox <- okResult(next.ID, "second")
		if res := <-reopening; res.Err != nil || res.SessionID != "second" {
			t.Fatalf("open after late close = %+v, want second", res)
		}
		wire.inbox <- closeResult(closed.ID, "first")
		wire.inbox <- okResult(create.ID, "first")
		synctest.Wait()
		if res := <-call(ChatAttach); res.Err != nil || res.SessionID != "second" {
			t.Fatalf("attach after duplicates = %+v, want second", res)
		}
		assertSessionCommits(t, commits, [2]string{"", "first"}, [2]string{"first", ""}, [2]string{"", "second"})
		if len(wire.requests) != 0 {
			t.Fatalf("unexpected extra mutation: %+v", <-wire.requests)
		}
	})
}

func TestDaemonChatDrainsQueuedMutationBeforeLeavingDeadLink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var commits [][2]string
		wire, chat := newDaemonWire(), &daemonChat{persist: captureSessionCommits(&commits).Persist}
		live := wire.session()
		if res, drop := chat.handle(t.Context(), live, "default", ChatRequest{Operation: ChatAttach}); !errors.Is(res.Err, context.DeadlineExceeded) || drop {
			t.Fatalf("attach = %+v, drop=%v, want local timeout", res, drop)
		}
		create := <-wire.requests
		// A worker can queue the result just before signaling disconnect. The
		// daemon must not throw away a definitive result with the old link.
		wire.inbox <- okResult(create.ID, "confirmed-before-disconnect")
		close(wire.done)
		if stop, ready := chat.serveLink(t.Context(), live, "default", nil); stop || !ready {
			t.Fatalf("ended link: stop=%v ready=%v", stop, ready)
		}
		if chat.sid != "confirmed-before-disconnect" {
			t.Fatalf("retained SID = %q, want confirmed-before-disconnect", chat.sid)
		}
		assertSessionCommits(t, commits, [2]string{"", "confirmed-before-disconnect"})
		if len(wire.requests) != 0 {
			t.Fatalf("unexpected extra mutation: %+v", <-wire.requests)
		}
	})
}

func TestDaemonChatRetainsUnconfirmedMutationAcrossReconnect(t *testing.T) {
	for _, tt := range []struct {
		name      string
		operation ChatOperation
		wireOp    core5.MessageType
		target    string
	}{
		{"create", ChatAttach, core5.TypeCreate, ""},
		{"close", ChatClose, core5.TypeClose, "first"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first, second := newDaemonWire(), newDaemonWire()
				dials := make(chan *daemonWire, 2)
				attempts := 0
				call, stop := startDaemonTest(t, func(context.Context) (Session, error) {
					attempts++
					if attempts == 1 {
						dials <- first
						return first.session(), nil
					}
					dials <- second
					return second.session(), nil
				}, DaemonSessionState{})
				defer stop()
				<-dials
				if tt.target != "" {
					opening := call(ChatAttach)
					create := <-first.requests
					if create.Type != core5.TypeCreate {
						t.Fatalf("setup request = %+v", create)
					}
					first.inbox <- okResult(create.ID, tt.target)
					if res := <-opening; res.Err != nil || res.SessionID != tt.target {
						t.Fatalf("setup attach = %+v", res)
					}
				}
				waiting := call(tt.operation)
				mutation := <-first.requests
				if mutation.Type != tt.wireOp || mutation.ID == "" || mutation.Payload.SessionID != tt.target {
					t.Fatalf("mutation request = %+v", mutation)
				}
				res := <-waiting
				if !errors.Is(res.Err, context.DeadlineExceeded) || !strings.Contains(res.Err.Error(), mutation.ID) {
					t.Fatalf("mutation response = %+v, want timeout with correlation %q", res, mutation.ID)
				}
				close(first.done)
				if got := <-dials; got != second {
					t.Fatal("did not reconnect")
				}
				for _, op := range []ChatOperation{ChatAttach, ChatNew, ChatSend, ChatClose} {
					if got := <-call(op); got.Err != res.Err {
						t.Fatalf("operation %v after reconnect = %+v, want retained unconfirmed mutation", op, got)
					}
				}
				if len(first.requests) != 0 || len(second.requests) != 0 {
					t.Fatalf("unexpected wire requests: first=%d second=%d", len(first.requests), len(second.requests))
				}
			})
		})
	}
}

func captureSessionCommits(commits *[][2]string) DaemonSessionState {
	return DaemonSessionState{Persist: func(previous, next string) error {
		*commits = append(*commits, [2]string{previous, next})
		return nil
	}}
}

func assertSessionCommits(t *testing.T, got [][2]string, want ...[2]string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("persisted transitions = %q, want %q", got, want)
	}
}

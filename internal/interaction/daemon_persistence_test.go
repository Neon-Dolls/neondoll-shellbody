package interaction

import (
	"bytes"
	"errors"
	"testing"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/link/core5"
)

func TestDaemonChatLateReplacementUpdatesRefusedID(t *testing.T) {
	var commits [][2]string
	c := daemonChat{
		sid: "refused", blocked: ErrResumeUnavailable,
		persist: captureSessionCommits(&commits).Persist,
		pending: &daemonMutation{
			request: core5.SessionRequest{Version: core5.SessionControlVersion, Type: core5.TypeCreate, ID: "new"},
			err:     errors.New("creation not confirmed"),
		},
	}
	if _, ok := c.acceptMutationResult(okResult("unrelated", "wrong")); ok || c.sid != "refused" {
		t.Fatalf("uncorrelated result replaced session: %q", c.sid)
	}
	for _, status := range []string{`"closed"`, `""`} {
		invalid := bytes.ReplaceAll(okResult("new", "wrong"), []byte(`"active"`), []byte(status))
		if _, ok := c.acceptMutationResult(invalid); ok || c.sid != "refused" || c.pending == nil {
			t.Fatalf("invalid status %s accepted: sid=%q pending=%v", status, c.sid, c.pending)
		}
	}
	assertSessionCommits(t, commits)
	if res, ok := c.acceptMutationResult(okResult("new", "replacement")); !ok || res.Err != nil || res.SessionID != "replacement" || c.blocked != nil || c.pending != nil {
		t.Fatalf("late /new result: %+v accepted=%v blocked=%v pending=%v", res, ok, c.blocked, c.pending)
	}
	assertSessionCommits(t, commits, [2]string{"refused", "replacement"})
}

func TestDaemonChatPersistenceFailureDoesNotReplayOrDropLink(t *testing.T) {
	wire := newDaemonWire()
	ioErr := errors.New("disk unavailable")
	c := daemonChat{
		persist: func(_, _ string) error { return ioErr },
		pending: &daemonMutation{request: core5.SessionRequest{Version: core5.SessionControlVersion, Type: core5.TypeCreate, ID: "create"}},
	}
	if res, ok := c.acceptMutationResult(okResult("create", "confirmed")); !ok || !errors.Is(res.Err, ioErr) || c.sid != "confirmed" || c.pending != nil {
		t.Fatalf("confirmed result with failed persistence: %+v accepted=%v sid=%q pending=%v", res, ok, c.sid, c.pending)
	}
	for _, op := range []ChatOperation{ChatAttach, ChatSend, ChatClose, ChatNew} {
		if res, drop := c.handle(t.Context(), wire.session(), "default", ChatRequest{Operation: op}); drop || !errors.Is(res.Err, ioErr) {
			t.Fatalf("operation %v after failed persistence: %+v, drop=%v", op, res, drop)
		}
	}
	if len(wire.requests) != 0 {
		t.Fatalf("created wire request while blocked: %+v", <-wire.requests)
	}
}

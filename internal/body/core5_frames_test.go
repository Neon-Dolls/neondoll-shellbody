package body

import (
	"context"
	"encoding/json"
	"errors"
	"syscall"
	"testing"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/link/core5"
)

func TestCore5FrameSessionRoutesChatDuringExecution(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, peer := core5Socket(t)
	frames := startCore5Frames(ctx, sess)
	defer frames.Close()
	req, marker, gate := gatedCore5Request(t, "mixed")
	sendCore5Request(t, peer, req)
	waitCore5PID(t, marker)

	// Both directions of chat must work before we release the worker.
	if err := frames.Write(ctx, map[string]string{"type": "message", "id": "chat"}); err != nil {
		t.Fatal(err)
	}
	var chat core5.Envelope
	if err := peer.ReadJSON(&chat); err != nil || chat.ID != "chat" {
		t.Fatalf("outbound chat: %+v, %v", chat, err)
	}
	if err := peer.WriteJSON(map[string]string{"type": "message", "id": "answer"}); err != nil {
		t.Fatal(err)
	}
	data, err := frames.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &chat); err != nil || chat.ID != "answer" {
		t.Fatalf("inbound chat: %s, %v", data, err)
	}
	releaseCore5Gate(t, gate, "fixture done")
	if got := requireCore5Result(t, peer, req, core5.ExecutionStatusSuccess); got.Payload.Result["stdout"] != "fixture done" {
		t.Fatalf("result: %+v", got)
	}

	req, marker, _ = gatedCore5Request(t, "interrupted")
	sendCore5Request(t, peer, req)
	pid := waitCore5PID(t, marker)
	_ = peer.Close()
	select {
	case <-frames.Done():
	case <-ctx.Done():
		t.Fatal("connection never shut down")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("worker not reaped before Done: %v", err)
	}
	if _, err := frames.Read(ctx); err == nil {
		t.Fatal("read after disconnect succeeded")
	}
}

package interaction

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/terminal"
)

func TestConversationResumesWithoutTerminalInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	in, input := io.Pipe()
	defer in.Close()
	defer input.Close()
	disconnected := make(chan struct{})
	opened, resumed := make(chan string, 1), make(chan string, 1)
	original, replacement := newScripted(), newScripted()
	dials := 0
	var resumedCtx context.Context
	dialer := func(dialCtx context.Context) (Session, error) {
		dials++
		if dials == 1 {
			s := original.session()
			s.Done = disconnected
			return s, nil
		}
		resumedCtx = dialCtx
		s := replacement.session()
		write := s.Write
		s.Write = func(ctx context.Context, value any) error {
			if err := dialCtx.Err(); err != nil {
				return err
			}
			return write(ctx, value)
		}
		return s, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := RunConversation(ctx, dialer, "core", in, io.Discard, StatusReporterFunc(func(status string) {
			switch status {
			case "connected (session=sess-1)":
				opened <- status
			case "resumed (session=sess-1)":
				resumed <- status
			}
		}))
		done <- err
	}()
	select {
	case <-opened:
	case <-ctx.Done():
		t.Fatal("conversation did not open")
	}
	close(disconnected)
	select {
	case <-resumed:
	case <-ctx.Done():
		t.Fatal("conversation did not resume while terminal was idle")
	}
	if _, err := io.WriteString(input, "after idle resume\n"); err != nil {
		t.Fatal(err)
	}
	_ = input.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("conversation did not close")
	}
	if dials != 2 || replacement.createCount != 0 || replacement.selectCount != 1 || replacement.selectedIDs[0] != "sess-1" {
		t.Fatalf("dials=%d, creates=%d, selected IDs=%v", dials, replacement.createCount, replacement.selectedIDs)
	}
	if len(replacement.interactionTexts) != 1 || replacement.interactionTexts[0] != "after idle resume" {
		t.Fatalf("resumed transport received interactions %q", replacement.interactionTexts)
	}
	if resumedCtx.Err() != context.Canceled {
		t.Fatalf("resumed transport context after shutdown: %v", resumedCtx.Err())
	}
}

func TestConversationEOFInterruptsIdleResumeForBoundedCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	in, input := io.Pipe()
	defer in.Close()
	defer input.Close()
	transportDone := make(chan struct{})
	selectStarted := make(chan struct{})
	original, stalled, cleanup := newScripted(), newScripted(), newScripted()
	dials, live := 0, 0
	dialer := func(ctx context.Context) (Session, error) {
		dials++
		if live != 0 {
			return Session{}, errors.New("dialed before closing previous transport")
		}
		var s Session
		switch dials {
		case 1:
			s = original.session()
			s.Done = transportDone
		case 2:
			return Session{}, errors.New("Core temporarily unreachable")
		case 3:
			s = stalled.session()
			s.Read = func(ctx context.Context) ([]byte, error) {
				close(selectStarted)
				<-ctx.Done()
				return nil, ctx.Err()
			}
		case 4:
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > closeAfterDisconnectDeadline {
				return Session{}, errors.New("EOF cleanup dial has no bounded deadline")
			}
			s = cleanup.session()
		default:
			return Session{}, errors.New("unexpected dial")
		}
		live++
		s.Close = func() error {
			live--
			return nil
		}
		return s, nil
	}
	type outcome struct {
		res *terminal.Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := RunConversation(ctx, dialer, "core", in, io.Discard, StatusReporterFunc(func(status string) {
			if status == "connected (session=sess-1)" {
				close(transportDone)
			}
		}))
		done <- outcome{res, err}
	}()
	select {
	case <-selectStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("idle recovery did not attempt to select the session")
	}
	_ = input.Close()
	select {
	case result := <-done:
		if result.err != nil || result.res == nil || result.res.EndedBy != terminal.EndEOF {
			t.Fatalf("result = %+v, error = %v; want clean EOF", result.res, result.err)
		}
	case <-time.After(closeAfterDisconnectDeadline + time.Second):
		t.Fatal("EOF did not interrupt idle reconnect and enter bounded cleanup")
	}
	if live != 0 || dials != 4 {
		t.Fatalf("live transports = %d, dials = %d; want 0 and 4", live, dials)
	}
	if cleanup.createCount != 0 || cleanup.selectCount != 1 || cleanup.selectedIDs[0] != "sess-1" || cleanup.writeCount != 2 {
		t.Fatalf("cleanup created %d sessions, selected %v, wrote %d frames; want only select/close of sess-1", cleanup.createCount, cleanup.selectedIDs, cleanup.writeCount)
	}
}

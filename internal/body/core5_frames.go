package body

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/execution"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/link/core5"
)

// Core5Frames is the conversation side of a single authenticated execution
// connection. Only the execution session's reader touches the socket.
type Core5Frames struct {
	session *Core5Session
	inbox   chan []byte
	done    chan struct{}
	err     error // published by closing done, after the execution workers have exited
}

// DialCore5Frames authenticates once, advertises the execution adapter, then
// starts the shared reader. The caller owns the session and must close it
// before dialing a replacement.
func DialCore5Frames(ctx context.Context, url string, creds Core5Credentials, adapter *execution.Core5Adapter) (*Core5Frames, string, error) {
	if err := creds.validate(); err != nil {
		return nil, "", &PermanentError{Op: "local-credentials", Err: err}
	}
	if adapter == nil {
		return nil, "", &PermanentError{Op: "local-credentials", Err: errors.New("execution adapter must not be nil")}
	}
	s, id, err := authenticateCore5(ctx, url, creds, adapter)
	if err != nil {
		return nil, "", err
	}
	if err := s.AdvertiseCapabilities(ctx, execution.AdvertisedCore5()); err != nil {
		_ = s.Close()
		return nil, "", fmt.Errorf("body: advertise capabilities: %w", err)
	}
	return startCore5Frames(ctx, s), id, nil
}

func authenticateCore5(ctx context.Context, url string, creds Core5Credentials, adapter *execution.Core5Adapter) (*Core5Session, string, error) {
	s, err := dialCore5(ctx, url, creds, adapter)
	if err != nil {
		return nil, "", err
	}
	// Close the socket to interrupt a stalled handshake, but never leave an
	// authentication read deadline on the long-lived connection.
	authCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stop := context.AfterFunc(authCtx, s.beginShutdown)
	id, err := s.Authenticate(authCtx)
	stop()
	if ctxErr := authCtx.Err(); ctxErr != nil {
		err = ctxErr
	}
	if err != nil {
		_ = s.Close()
		return nil, "", err
	}
	return s, id, nil
}

func startCore5Frames(ctx context.Context, s *Core5Session) *Core5Frames {
	f := &Core5Frames{session: s, inbox: make(chan []byte, 64), done: make(chan struct{})}
	go func() {
		f.err = s.serve(ctx, f.route)
		close(f.done)
	}()
	return f
}

func (f *Core5Frames) route(kind string, data []byte) error {
	switch kind {
	case string(core5.TypeResult), string(core5.KindMessage), string(core5.KindSystem):
		// Never block the sole reader, even if the terminal is idle. If the
		// bounded inbox is exhausted, fail the transport rather than silently
		// dropping a reply or losing disconnect detection for running workers.
		select {
		case f.inbox <- data:
		default:
			return errors.New("body: conversation inbox full")
		}
	}
	return nil
}

func (f *Core5Frames) Write(ctx context.Context, value any) error {
	return f.session.writeFrame(ctx, value)
}

func (f *Core5Frames) Read(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.done:
		return nil, f.readError()
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.done:
		return nil, f.readError()
	case data := <-f.inbox:
		return data, nil
	}
}

func (f *Core5Frames) readError() error {
	if f.err != nil {
		return f.err
	}
	return io.EOF
}

// Done closes after socket shutdown and all execution workers have joined.
func (f *Core5Frames) Done() <-chan struct{} { return f.done }

// IdleFrames lets a sole conversation consumer discard unsolicited or late
// frames when it has no outstanding request. Do not consume it alongside Read.
func (f *Core5Frames) IdleFrames() <-chan []byte { return f.inbox }

func (f *Core5Frames) Close() error {
	err := f.session.Close()
	<-f.done
	return err
}

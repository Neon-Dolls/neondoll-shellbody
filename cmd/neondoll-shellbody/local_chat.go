package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/interaction"
)

const attachmentHandoffWindow = 250 * time.Millisecond

// serveLocalChat limits input ownership to one terminal at a time. Socket
// lifetime is independent of the Core link and its execution workers.
func serveLocalChat(ctx context.Context, listener net.Listener, bodyID string, requests chan<- interaction.ChatRequest) error {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	var clients sync.WaitGroup
	defer func() { cancel(); clients.Wait() }()
	active := make(chan struct{}, 1)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept local chat: %w", err)
		}
		select {
		case active <- struct{}{}:
		default:
			// A new dial can arrive before the old terminal's EOF reaches its
			// reader. Let one contender wait for the actual release, without
			// forwarding its input or evicting a still-connected owner.
			timer := time.NewTimer(attachmentHandoffWindow)
			select {
			case active <- struct{}{}:
				timer.Stop()
			case <-ctx.Done():
				timer.Stop()
				_ = conn.Close()
				return nil
			case <-timer.C:
				_ = conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
				_, _ = fmt.Fprintln(conn, "another terminal is attached; detach it before retrying")
				_ = conn.Close()
				continue
			}
		}
		clients.Go(func() {
			defer func() { <-active }()
			serveLocalTerminal(ctx, conn, bodyID, requests)
		})
	}
}

func serveLocalTerminal(daemonCtx context.Context, conn net.Conn, bodyID string, requests chan<- interaction.ChatRequest) {
	ctx, cancel := context.WithCancel(daemonCtx)
	readerDone := make(chan struct{})
	// Canceling on peer EOF also interrupts any blocked output to that peer.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() { stop(); cancel(); _ = conn.Close(); <-readerDone }()

	lines := make(chan string, 16)
	go func() {
		defer close(readerDone)
		defer cancel() // EOF, socket loss, invalid input or overflow only detach
		scanner := bufio.NewScanner(conn)
		scanner.Split(scanCompleteChatLine)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			default:
				return // bound memory and never block detection of a lost peer
			}
		}
	}()

	write := func(s string) bool {
		if ctx.Err() != nil {
			return false
		}
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, err := fmt.Fprintln(conn, s)
		return err == nil
	}
	call := func(op interaction.ChatOperation, line string) (interaction.ChatResponse, bool) {
		reply := make(chan interaction.ChatResponse, 1)
		if ctx.Err() != nil {
			return interaction.ChatResponse{}, false
		}
		select {
		case requests <- interaction.ChatRequest{Operation: op, Line: line, Reply: reply}:
		case <-ctx.Done():
			return interaction.ChatResponse{}, false
		}
		select {
		case result := <-reply:
			return result, ctx.Err() == nil
		case <-ctx.Done():
			return interaction.ChatResponse{}, false
		}
	}
	attached := func(sid string) bool {
		return write(fmt.Sprintf("attached (body_id=%s session=%s); Ctrl-D / Ctrl-C to detach, /close to close", bodyID, sid))
	}
	result, ok := call(interaction.ChatAttach, "")
	if !ok {
		return
	}
	if result.Err != nil {
		if !errors.Is(result.Err, interaction.ErrResumeUnavailable) {
			write(fmt.Sprintf("chat unavailable: %v", result.Err))
			return
		}
		if !write(fmt.Sprintf("chat unavailable: %v; type /new and press Enter to start a fresh conversation, or Ctrl-D / Ctrl-C to detach", result.Err)) {
			return
		}
	} else if !attached(result.SessionID) {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case line := <-lines:
			if line == "/new" {
				result, ok := call(interaction.ChatNew, "")
				if !ok {
					return
				}
				if result.Err != nil {
					if !write(fmt.Sprintf("chat: %v", result.Err)) {
						return
					}
				} else if !attached(result.SessionID) {
					return
				}
				continue
			}
			if line == "/close" {
				result, ok := call(interaction.ChatClose, "")
				if !ok {
					return
				}
				if result.Err != nil {
					if !write(fmt.Sprintf("chat: %v", result.Err)) {
						return
					}
					continue
				}
				write(fmt.Sprintf("closed conversation %s", result.SessionID))
				return
			}
			result, ok := call(interaction.ChatSend, line)
			if !ok {
				return
			}
			if result.Err != nil {
				result.Text = fmt.Sprintf("chat: %v", result.Err)
			}
			if !write(result.Text) {
				return
			}
		}
	}
}

// EOF detaches, so an unterminated command must not mutate a conversation.
func scanCompleteChatLine(data []byte, atEOF bool) (int, []byte, error) {
	if atEOF && bytes.IndexByte(data, '\n') < 0 {
		return 0, nil, nil
	}
	return bufio.ScanLines(data, atEOF)
}

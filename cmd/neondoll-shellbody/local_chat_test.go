package main

import (
	"bufio"
	"context"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/interaction"
)

func TestLocalChatWaitsForDepartingOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		listener := &terminalTestListener{incoming: make(chan net.Conn), done: make(chan struct{})}
		requests := make(chan interaction.ChatRequest)
		go func() { _ = serveLocalChat(ctx, listener, "original-body", requests) }()

		first, oldSocket := net.Pipe()
		old := &terminalReadGate{Conn: oldSocket, eof: make(chan struct{}), release: make(chan struct{})}
		listener.incoming <- old
		attachRequest := func() {
			t.Helper()
			select {
			case req := <-requests:
				if req.Operation != interaction.ChatAttach {
					t.Errorf("operation = %v, want ChatAttach", req.Operation)
				}
				req.Reply <- interaction.ChatResponse{SessionID: "original-session"}
			case <-time.After(time.Second):
				t.Error("no attach request")
			}
		}
		readBanner := func(conn net.Conn) string {
			t.Helper()
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
			line, err := bufio.NewReader(conn).ReadString('\n')
			if err != nil {
				t.Errorf("read local terminal banner: %v", err)
			}
			return line
		}
		const identity = "attached (body_id=original-body session=original-session)"
		attachRequest()
		if got := readBanner(first); !strings.Contains(got, identity) {
			t.Errorf("first banner = %q, want %q", got, identity)
		}
		_ = first.Close()
		<-old.eof // The old peer closed, but its server-side read has not returned.

		second, next := net.Pipe()
		defer second.Close()
		banner := make(chan string, 1)
		go func() { banner <- readBanner(second) }()
		listener.incoming <- next
		synctest.Wait() // The server has accepted the replacement with old EOF held.
		select {
		case req := <-requests:
			t.Errorf("started operation %v before the old owner released", req.Operation)
			req.Reply <- interaction.ChatResponse{SessionID: "original-session"}
		default:
		}
		close(old.release)
		select {
		case got := <-banner:
			t.Fatalf("immediate replacement rejected before old EOF was released: %q", got)
		default:
		}
		attachRequest()
		if got := <-banner; !strings.Contains(got, identity) {
			t.Fatalf("replacement banner = %q, want %q", got, identity)
		}
	})
}

type terminalTestListener struct {
	incoming chan net.Conn
	done     chan struct{}
}

func (l *terminalTestListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.incoming:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *terminalTestListener) Close() error   { close(l.done); return nil }
func (l *terminalTestListener) Addr() net.Addr { return nil }

type terminalReadGate struct {
	net.Conn
	eof, release chan struct{}
}

func (c *terminalReadGate) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		close(c.eof)
		<-c.release
	}
	return n, err
}

func TestLocalChatRequiresEnterForCommands(t *testing.T) {
	for _, input := range []string{"/new", "/close", "/new\n/close\r\n/new"} {
		t.Run(input, func(t *testing.T) {
			scanner := bufio.NewScanner(strings.NewReader(input))
			scanner.Split(scanCompleteChatLine)
			var got []string
			for scanner.Scan() {
				got = append(got, scanner.Text())
			}
			var want []string
			if strings.Contains(input, "\n") {
				want = []string{"/new", "/close"}
			}
			if err := scanner.Err(); err != nil || !slices.Equal(got, want) {
				t.Fatalf("scanned %q (%v), want %q", got, err, want)
			}
		})
	}
}

// Package terminal provides the terminal embodiment of the Shell Body,
// cleanly separated from main.
//
// A terminal is a line-oriented input/output boundary: it reads input and
// produces output. For the M1 milestone the Shell Body performs no Doll
// cognition, so the terminal applies a deterministic Reflex to each line
// (a stateless echo) and must never fabricate a Doll response. The
// interactive loop drives input until clean EOF or context cancellation
// (Ctrl-C / SIGINT), then shuts down without corrupting durable Body state.
package terminal

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
)

// Reflex transforms one input line into an output line deterministically.
// It is the seam where later milestones (Doll Link sessions, capability
// execution) will plug real behavior in. M1 ships a deterministic echo.
type Reflex func(line string) string

// Echo is the deterministic M1 reflex: it reports the line back with its
// sequence number. It is purely mechanical and never impersonates a Doll.
func Echo(line string, n int) string {
	return fmt.Sprintf("[%d] %s", n, line)
}

// Terminal is a line-oriented input/output boundary.
type Terminal struct {
	in  *bufio.Reader
	out io.Writer
	fn  func(line string, n int) string
}

// New returns a Terminal reading from r and writing to w, applying fn to
// each line. fn defaults to Echo when nil.
func New(r io.Reader, w io.Writer, fn func(line string, n int) string) *Terminal {
	if fn == nil {
		fn = Echo
	}
	return &Terminal{in: bufio.NewReader(r), out: w, fn: fn}
}

// Result describes a completed interactive run.
type Result struct {
	// LinesIn is how many lines were read from input.
	LinesIn int
	// EndedBy describes what terminated the run.
	EndedBy string
}

// End reasons.
const (
	EndEOF       = "eof"
	EndCancelled = "cancelled"
)

// ErrQueueFull indicates that dispatch stopped with unsent input.
var ErrQueueFull = errors.New("terminal: reconnect queue full; discarding unsent input")

// Run drives the interactive loop until clean EOF or ctx cancellation
// (Ctrl-C / SIGINT). It reads each line, applies the reflex, and writes the
// result. On EOF it returns EndEOF; on context cancellation EndCancelled.
// Durable Body state is never touched here, so a run cannot corrupt it.
func (t *Terminal) Run(ctx context.Context) (*Result, error) {
	return t.RunWithWakeup(ctx, nil, nil)
}

// RunWithWakeup also handles a changing wakeup signal. state receives whether
// any lines await dispatch and returns the signal and whether dispatch is ready.
// While paused, the loop still reads stdin so EOF can abandon unsent lines.
// Both callbacks run on the line handler's goroutine; onWakeup must replace or
// clear a handled signal.
func (t *Terminal) RunWithWakeup(ctx context.Context, state func(hasInput bool) (signal <-chan struct{}, ready bool), onWakeup func() error) (*Result, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Lines are read in a goroutine so that a blocked read on stdin does not
	// prevent clean shutdown on Ctrl-C. A size-1 channel plus the ctx select
	// means cancellation returns even while a read is pending.
	lines := make(chan lineResult, 1)

	go t.readLoop(ctx, lines)

	res := &Result{}
	// Keep draining paused input for EOF, but don't buffer an unlimited stream
	// from a pipe if the consumer never becomes ready.
	const maxQueuedLines = 64
	var queue []string
	accept := func(lr lineResult) (bool, error) {
		if lr.err == io.EOF {
			res.EndedBy = EndEOF
			return true, nil
		}
		if lr.err != nil {
			return true, lr.err
		}
		res.LinesIn++
		if len(queue) == maxQueuedLines {
			return true, ErrQueueFull
		}
		queue = append(queue, lr.line)
		return false, nil
	}
	for {
		if ctx.Err() != nil {
			res.EndedBy = EndCancelled
			return res, nil
		}
		var signal <-chan struct{}
		ready := true
		if state != nil {
			signal, ready = state(len(queue) != 0)
		}
		if ready && len(queue) != 0 {
			// Handle a known disconnect before dispatching a line.
			select {
			case <-signal:
				if err := onWakeup(); err != nil {
					return res, err
				}
				continue
			default:
			}
			line := queue[0]
			n := res.LinesIn - len(queue) + 1
			queue[0] = ""
			queue = queue[1:]
			if _, err := fmt.Fprintln(t.out, t.fn(line, n)); err != nil {
				return res, err
			}
			continue
		}
		select {
		case <-signal:
			// EOF already buffered while paused takes precedence over resume.
			// If we read another line instead, loop and probe again.
			if !ready {
				select {
				case lr := <-lines:
					if stop, err := accept(lr); stop {
						return res, err
					}
					continue
				default:
				}
			}
			if err := onWakeup(); err != nil {
				return res, err
			}
		case <-ctx.Done():
			res.EndedBy = EndCancelled
			return res, nil
		case lr := <-lines:
			if stop, err := accept(lr); stop {
				return res, err
			}
		}
	}
}

// lineResult carries one read outcome.
type lineResult struct {
	line string
	err  error
}

// readLoop reads lines and sends them to ch until EOF or error.
func (t *Terminal) readLoop(ctx context.Context, ch chan<- lineResult) {
	send := func(result lineResult) bool {
		select {
		case <-ctx.Done():
			return false
		case ch <- result:
			return true
		}
	}
	for ctx.Err() == nil {
		line, err := t.in.ReadString('\n')
		if err != nil {
			// Deliver a final partial line (e.g. "hello" without trailing
			// newline) before signalling EOF. The partial has no trailing
			// newline, so it must not go through trimNewline.
			if len(line) > 0 && err == io.EOF {
				if !send(lineResult{line: stripCR(line)}) {
					return
				}
			}
			send(lineResult{err: err})
			return
		}
		if !send(lineResult{line: trimNewline(line)}) {
			return
		}
	}
}

func trimNewline(s string) string {
	s = s[:len(s)-1]
	return stripCR(s)
}

// stripCR removes a trailing carriage return, used for CRLF input.
func stripCR(s string) string {
	if len(s) > 0 && s[len(s)-1] == '\r' {
		s = s[:len(s)-1]
	}
	return s
}

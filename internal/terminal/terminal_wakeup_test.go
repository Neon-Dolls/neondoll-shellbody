package terminal

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestBufferedEOFPrecedesResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in, input := io.Pipe()
		defer in.Close()
		defer input.Close()
		var sends atomic.Int32
		term := New(in, io.Discard, func(line string, n int) string {
			sends.Add(1)
			return line
		})
		queued, proceed, resumed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		finished := make(chan struct{})
		var result *Result
		var err error
		go func() {
			defer close(finished)
			ready := false
			result, err = term.RunWithWakeup(context.Background(), func(hasInput bool) (<-chan struct{}, bool) {
				if ready {
					return nil, true
				}
				if hasInput {
					select {
					case <-queued:
					default:
						close(queued)
						<-proceed
					}
				}
				return resumed, false
			}, func() error {
				ready = true
				return nil
			})
		}()
		if _, err := io.WriteString(input, "queued\n"); err != nil {
			t.Fatal(err)
		}
		<-queued
		_ = input.Close()
		synctest.Wait() // EOF is now buffered while the dispatch loop is blocked.
		close(resumed)
		close(proceed)
		<-finished
		if err != nil || result.EndedBy != EndEOF || sends.Load() != 0 {
			t.Fatalf("result=%+v error=%v sends=%d; want EOF without dispatch", result, err, sends.Load())
		}
	})
}

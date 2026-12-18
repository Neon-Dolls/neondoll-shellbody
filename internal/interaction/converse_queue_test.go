package interaction

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/terminal"
)

func TestConversationQueuedLineDuringRecovery(t *testing.T) {
	for _, end := range []string{"eof", "cancel", "resume", "overflow"} {
		t.Run(end, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				in, input := io.Pipe()
				defer in.Close()
				defer input.Close()
				dropped, recovering, coreBack := make(chan struct{}), make(chan struct{}), make(chan struct{})
				original, resumed := newScripted(), newScripted()
				var recoveryErr error
				var cleanupJoined bool
				dials := 0
				dialer := func(ctx context.Context) (Session, error) {
					dials++
					switch dials {
					case 1:
						s := original.session()
						s.Done = dropped
						return s, nil
					case 2:
						close(recovering)
						select {
						case <-coreBack:
							return resumed.session(), nil
						case <-ctx.Done():
							recoveryErr = ctx.Err()
							return Session{}, recoveryErr
						}
					default:
						cleanupJoined = errors.Is(recoveryErr, context.Canceled)
						<-ctx.Done() // Core remains unavailable through the cleanup deadline.
						return Session{}, ctx.Err()
					}
				}
				type outcome struct {
					res *terminal.Result
					err error
				}
				done := make(chan outcome, 1)
				go func() {
					res, err := RunConversation(ctx, dialer, "core", in, io.Discard, StatusReporterFunc(func(status string) {
						if status == "connected (session=sess-1)" {
							close(dropped)
						}
					}))
					done <- outcome{res, err}
				}()
				<-recovering
				const line = "queued during recovery"
				const next = "next queued line"
				text, wantLines := line+"\n", 1
				if end == "resume" {
					text, wantLines = text+next+"\n", 2
				}
				if _, err := io.WriteString(input, text); err != nil {
					t.Fatal(err)
				}
				synctest.Wait() // The line is waiting on recovery before shutdown or resume.
				start := time.Now()
				switch end {
				case "resume":
					close(coreBack)
					synctest.Wait()
					_ = input.Close()
				case "cancel":
					cancel()
				case "eof":
					_ = input.Close()
				case "overflow":
					go func() {
						_, _ = io.WriteString(input, strings.Repeat(line+"\n", 64))
						_ = input.Close()
					}()
					wantLines = 65
				}
				select {
				case got := <-done:
					if time.Since(start) > closeAfterDisconnectDeadline {
						t.Fatalf("shutdown exceeded cleanup budget: %v", time.Since(start))
					}
					if got.res == nil || got.res.LinesIn != wantLines {
						t.Fatalf("got (%+v, %v), want %d input lines read", got.res, got.err, wantLines)
					}
					switch end {
					case "eof":
						if got.res.EndedBy != terminal.EndEOF || got.err == nil || !strings.Contains(got.err.Error(), `session "sess-1" may still be active on Core`) {
							t.Fatalf("got (%+v, %v), want EOF with active-session warning", got.res, got.err)
						}
						if !cleanupJoined || dials != 3 {
							t.Fatalf("cleanup did not follow canceled recovery: joined=%v, dials=%d", cleanupJoined, dials)
						}
					case "cancel":
						if got.res.EndedBy != terminal.EndCancelled || got.err != nil || !errors.Is(recoveryErr, context.Canceled) || dials != 2 {
							t.Fatalf("got (%+v, %v), recovery error=%v, dials=%d; want canceled without cleanup dial", got.res, got.err, recoveryErr, dials)
						}
					case "overflow":
						if !errors.Is(got.err, terminal.ErrQueueFull) || !errors.Is(got.err, context.DeadlineExceeded) || !cleanupJoined || dials != 3 {
							t.Fatalf("overflow: error=%v, joined=%v, dials=%d; want bounded cleanup after cancellation", got.err, cleanupJoined, dials)
						}
					case "resume":
						if got.err != nil || got.res.EndedBy != terminal.EndEOF || dials != 2 || resumed.createCount != 0 || len(resumed.selectedIDs) != 1 || resumed.selectedIDs[0] != "sess-1" || len(resumed.interactionTexts) != 2 || resumed.interactionTexts[0] != line || resumed.interactionTexts[1] != next {
							t.Fatalf("got (%+v, %v), dials=%d, selected=%v, inputs=%q; want each line sent once in order on sess-1", got.res, got.err, dials, resumed.selectedIDs, resumed.interactionTexts)
						}
					}
					if len(original.interactionTexts) != 0 || (end != "resume" && len(resumed.interactionTexts) != 0) {
						t.Fatal("queued input was sent without recovery")
					}
				case <-time.After(closeAfterDisconnectDeadline + time.Nanosecond):
					t.Fatal("conversation did not exit within the cleanup budget")
				}
			})
		})
	}
}

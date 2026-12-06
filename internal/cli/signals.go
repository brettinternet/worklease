package cli

import (
	"context"
	"errors"
	"os"
	"os/signal"
)

// ErrUserInterrupt is the cancellation cause when the user interrupts worklease
// with SIGINT (Ctrl-C), as distinguished from terminal shutdown (SIGTERM/SIGHUP).
var ErrUserInterrupt = errors.New("interrupted")

// SignalContext cancels on OS termination signals, distinguishing user
// interrupts (ErrUserInterrupt) from terminal shutdown signals (SIGTERM and,
// on Unix, SIGHUP) so long-running commands only clear OSC 7577 records on
// user-initiated exits.
func SignalContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, shutdownSignals()...)
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-ch:
			if sig == os.Interrupt {
				cancel(ErrUserInterrupt)
			} else {
				cancel(nil)
			}
		case <-done:
		case <-parent.Done():
		}
	}()
	return ctx, func() {
		signal.Stop(ch)
		close(done)
		cancel(nil)
	}
}

//go:build unix

package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func shutdownSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
}

// watchHangup cancels the returned context on SIGHUP so interactive and
// long-running sessions can shut down cleanly without clearing their OSC 7577
// record.
func watchHangup(parent context.Context) (context.Context, func()) {
	return signal.NotifyContext(parent, syscall.SIGHUP)
}

// watchContinue runs onContinue whenever the process resumes after SIGTSTP/SIGSTOP.
// The returned stop function waits for the signal goroutine to exit.
func watchContinue(ctx context.Context, onContinue func()) func() {
	if onContinue == nil {
		return func() {}
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGCONT)
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-ch:
				onContinue()
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
		<-stopped
	}
}

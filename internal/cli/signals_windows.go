//go:build !unix

package cli

import (
	"context"
	"os"
	"syscall"
)

func shutdownSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}

func watchHangup(parent context.Context) (context.Context, func()) {
	return parent, func() {}
}

func watchContinue(context.Context, func()) func() {
	return func() {}
}

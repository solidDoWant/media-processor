package ffmpeg

import (
	"context"

	"github.com/asticode/go-astiav"
)

// armIOInterrupter attaches a new IOInterrupter to fc and interrupts it when
// ctx is cancelled, so blocking FFmpeg I/O calls on fc return promptly.
//
// The returned release function stops the watcher goroutine, waits for it to
// exit and then frees the interrupter. Since go-astiav v0.43.0 the interrupt
// flag lives in C memory owned by the IOInterrupter (FFmpeg's callback and
// Interrupted() both dereference it), so release must only be called after fc
// has been closed and freed and after the last Interrupted() call.
func armIOInterrupter(ctx context.Context, fc *astiav.FormatContext) (*astiav.IOInterrupter, func()) {
	interrupter := astiav.NewIOInterrupter()
	fc.SetIOInterrupter(interrupter)

	stop := make(chan struct{})
	exited := make(chan struct{})

	go func() {
		defer close(exited)

		select {
		case <-ctx.Done():
			interrupter.Interrupt()
		case <-stop:
		}
	}()

	release := func() {
		close(stop)
		<-exited
		interrupter.Free()
	}

	return interrupter, release
}

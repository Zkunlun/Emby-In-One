package backend

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// streamIdleReader uses monotonic elapsed time. A positive inRead value is the
// current read's stamp, zero means no read, and -1 is claimed by the watchdog.
// The stamp lets expiry race safely with a completed read and its successor.
type streamIdleReader struct {
	src           io.Reader
	origin        time.Time
	started       chan struct{}
	readStartNano atomic.Int64
	inRead        atomic.Int64
	idleTimedOut  atomic.Bool
	needsStamp    bool
}

func newStreamIdleReader(src io.Reader) *streamIdleReader {
	return &streamIdleReader{src: src, origin: time.Now(), started: make(chan struct{}, 1), needsStamp: true}
}

func (r *streamIdleReader) Read(p []byte) (int, error) {
	stamp := r.readStartNano.Load()
	if r.needsStamp {
		stamp = max(stamp+1, time.Since(r.origin).Nanoseconds())
		r.readStartNano.Store(stamp)
	}
	r.inRead.Store(stamp)
	select {
	case r.started <- struct{}{}:
	default:
	}
	n, err := r.src.Read(p)
	r.inRead.CompareAndSwap(stamp, 0)
	r.needsStamp = n > 0
	return n, err
}

func (r *streamIdleReader) watch(ctx context.Context, cancel context.CancelFunc, idle time.Duration) func() {
	done := make(chan struct{})
	var worker sync.WaitGroup
	worker.Add(1)
	go func() {
		defer worker.Done()
		timer := time.NewTimer(idle)
		defer timer.Stop()
		var armed int64
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-r.started:
			case <-timer.C:
				armed = 0
			}

			stamp := r.inRead.Load()
			if stamp <= 0 {
				continue
			}
			remaining := idle - (time.Since(r.origin) - time.Duration(stamp))
			if remaining > 0 {
				if armed != stamp {
					timer.Reset(remaining)
					armed = stamp
				}
				continue
			}
			if r.inRead.CompareAndSwap(stamp, -1) {
				if ctx.Err() == nil {
					r.idleTimedOut.Store(true)
					cancel()
				}
				return
			}
		}
	}()
	return func() {
		close(done)
		worker.Wait()
	}
}

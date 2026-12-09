//go:build linux

package main

import (
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// window is the credit of a stream of output to the host: how much more the
// guest may send of it that the host did not take yet.
//
// libkrun writes what the guest sends to the sockets of the host from the
// thread of the VM, and waits there while a socket is full: output that the
// host stopped reading would stop every stream of the VM. So the host always
// reads, and grants credit as it passes the output on. A host that falls
// behind then stops the processes that write the output, as a full pipe
// would, and nothing else.
type window struct {
	mu     sync.Mutex
	cond   sync.Cond
	credit int64
	closed bool
}

func newWindow(credit int64) *window {
	w := &window{credit: credit}
	w.cond.L = &w.mu
	return w
}

// grant adds credit that the host granted.
func (w *window) grant(n int64) {
	if n <= 0 {
		return
	}
	w.mu.Lock()
	w.credit += n
	w.mu.Unlock()
	w.cond.Broadcast()
}

// close ends the waits for credit, once the host is gone.
func (w *window) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.cond.Broadcast()
}

// take waits for credit, and returns how much of n bytes may be sent: none
// once the host is gone.
func (w *window) take(n int) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	for w.credit <= 0 && !w.closed {
		w.cond.Wait()
	}
	if w.closed {
		return 0
	}
	k := min(int64(n), w.credit)
	w.credit -= k
	return int(k)
}

// relay sends the output of processes to a stream of the host.
type relay struct {
	src      *os.File
	dst      *os.File
	window   *window
	draining atomic.Bool
}

// relayOutput sends what src gives to dst within the credit of the window
// until src ends, and then closes both. Once the host is gone, the output is
// read and dropped, so that the processes do not block or get EPIPE.
func relayOutput(src, dst *os.File, w *window, wg *sync.WaitGroup) *relay {
	r := &relay{src: src, dst: dst, window: w}
	wg.Go(r.run)
	return r
}

func (r *relay) run() {
	defer r.dst.Close()
	defer r.src.Close()
	buf := make([]byte, 32<<10)
	sending := true
	for {
		if r.draining.Load() {
			_ = r.src.SetReadDeadline(time.Now().Add(drainTimeout))
		}
		// A pipe ends once nothing has it open for writing, and a
		// terminal fails with EIO once nothing has it open.
		n, err := r.src.Read(buf)
		if n > 0 && sending {
			sending = r.send(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func (r *relay) send(b []byte) bool {
	for len(b) > 0 {
		n := r.window.take(len(b))
		if n == 0 {
			return false
		}
		if _, err := r.dst.Write(b[:n]); err != nil {
			return false
		}
		b = b[n:]
	}
	return true
}

// drain ends the relay once the output stays idle for drainTimeout, as
// processes that a command left behind may keep it open. What they write
// later is lost, as with conmon.
func (r *relay) drain() {
	r.draining.Store(true)
	_ = r.src.SetReadDeadline(time.Now().Add(drainTimeout))
}

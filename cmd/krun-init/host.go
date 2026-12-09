//go:build linux

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"go.podman.io/podman/v6/pkg/krun"
)

// maxRequest is the size of the longest request, an exec session with its
// environment.
const maxRequest = 1 << 20

// host is the control stream to krunmon.
type host struct {
	mu sync.Mutex // protects writes to f
	f  *os.File
	// console is the terminal of the container, if it has one, which the
	// host may resize at any time.
	console *console
	// windows are the credit of the output of the container.
	windows  map[string]*window
	requests chan krun.Request // closed when the host is gone
	powerOff chan struct{}
}

func newHost(f *os.File, console *console, windows map[string]*window) *host {
	h := &host{
		f:        f,
		console:  console,
		windows:  windows,
		requests: make(chan krun.Request),
		powerOff: make(chan struct{}),
	}
	go h.read()
	return h
}

func (h *host) send(event krun.Event) {
	b, err := json.Marshal(event)
	if err == nil {
		h.mu.Lock()
		_, err = h.f.Write(append(b, '\n'))
		h.mu.Unlock()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "krun-init: sending an event:", err)
	}
}

func (h *host) read() {
	defer close(h.powerOff)
	defer close(h.requests)
	sc := bufio.NewScanner(h.f)
	sc.Buffer(nil, maxRequest)
	for sc.Scan() {
		var req krun.Request
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			fmt.Fprintln(os.Stderr, "krun-init: invalid request:", err)
			continue
		}
		switch req.Op {
		case krun.OpPowerOff:
			return
		case krun.OpResize:
			// Before the container runs, too.
			h.console.resize(req.Height, req.Width)
			continue
		case krun.OpCredit:
			if w := h.windows[req.Stream]; w != nil {
				w.grant(req.Bytes)
			}
			continue
		}
		h.requests <- req
	}
}

// serve handles the requests of the host.
func (h *host) serve(ctr *container) {
	for req := range h.requests {
		// Requests may take a while, and must not hold up others.
		go func() {
			reply := krun.Event{Event: krun.EventReply, ID: req.ID}
			var err error
			switch req.Op {
			case krun.OpKill:
				err = ctr.kill(req.Signal, req.All)
			case krun.OpExec:
				err = ctr.exec(req)
			default:
				err = fmt.Errorf("unknown request %q", req.Op)
			}
			if err != nil {
				reply.Error = err.Error()
			}
			h.send(reply)
		}()
	}
}

// waitPowerOff waits until the host read everything. The host ends the VM if
// that takes too long.
func (h *host) waitPowerOff() {
	for {
		select {
		case <-h.powerOff:
			return
		case _, ok := <-h.requests:
			if !ok {
				return
			}
		}
	}
}

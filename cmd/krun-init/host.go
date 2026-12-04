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

// host is the control stream to krunmon.
type host struct {
	mu       sync.Mutex // protects writes to f
	f        *os.File
	requests chan krun.Request // closed when the host is gone
	powerOff chan struct{}
}

func newHost(f *os.File) *host {
	h := &host{f: f, requests: make(chan krun.Request), powerOff: make(chan struct{})}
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
	for sc.Scan() {
		var req krun.Request
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			fmt.Fprintln(os.Stderr, "krun-init: invalid request:", err)
			continue
		}
		if req.Op == krun.OpPowerOff {
			return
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

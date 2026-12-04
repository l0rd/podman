//go:build linux

package main

import (
	"errors"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// processes starts processes, and reaps them and those that they leave behind.
// os/exec cannot be used next to it, as both would wait for the same ones.
type processes struct {
	mu      sync.Mutex
	waiters map[int]chan syscall.WaitStatus
	// exited holds the status of processes that nobody waits for yet. Only
	// the few that crun leaves behind get here.
	exited map[int]syscall.WaitStatus
	wakeup chan struct{}
}

func newProcesses() *processes {
	p := &processes{
		waiters: map[int]chan syscall.WaitStatus{},
		exited:  map[int]syscall.WaitStatus{},
		wakeup:  make(chan struct{}, 1),
	}
	go p.reap()
	return p
}

func (p *processes) reap() {
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, syscall.WALL, nil)
		switch {
		case err == nil:
			p.mu.Lock()
			if ch, ok := p.waiters[pid]; ok {
				delete(p.waiters, pid)
				ch <- status
			} else {
				p.exited[pid] = status
			}
			p.mu.Unlock()
		case errors.Is(err, unix.ECHILD):
			<-p.wakeup // until there is a process to wait for
		}
	}
}

func (p *processes) notify() {
	select {
	case p.wakeup <- struct{}{}:
	default:
	}
}

// wait returns a channel that gets the status of a process when it exits.
func (p *processes) wait(pid int) <-chan syscall.WaitStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitLocked(pid)
}

func (p *processes) waitLocked(pid int) <-chan syscall.WaitStatus {
	ch := make(chan syscall.WaitStatus, 1)
	if status, ok := p.exited[pid]; ok {
		delete(p.exited, pid)
		ch <- status
	} else {
		p.waiters[pid] = ch
	}
	p.notify()
	return ch
}

// run runs a program with the given files as standard input, output and error,
// and waits for it.
func (p *processes) run(argv []string, files [3]uintptr) (syscall.WaitStatus, error) {
	p.mu.Lock() // no reaping before it is known who waits
	pid, err := syscall.ForkExec(argv[0], argv, &syscall.ProcAttr{
		Dir:   "/",
		Env:   []string{"PATH=/bin"},
		Files: files[:],
		Sys:   &syscall.SysProcAttr{Setsid: true},
	})
	if err != nil {
		p.mu.Unlock()
		return 0, err
	}
	ch := p.waitLocked(pid)
	p.mu.Unlock()
	return <-ch, nil
}

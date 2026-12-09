//go:build linux

package main

import (
	"errors"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// staleExit is how long the status of a process that nobody waits for is
// kept: long enough for whoever started it to ask, and too short for its PID
// to be another process.
const staleExit = 10 * time.Second

// processes starts processes, and reaps them and those that they leave behind.
// os/exec cannot be used next to it, as both would wait for the same ones.
type processes struct {
	mu      sync.Mutex
	waiters map[int]chan syscall.WaitStatus
	// exited holds the status of processes that nobody waits for yet: the
	// few that crun leaves behind, and commands that exit before they are
	// waited for.
	exited map[int]exitStatus
	wakeup chan struct{}
}

type exitStatus struct {
	status syscall.WaitStatus
	at     time.Time
}

func newProcesses() *processes {
	p := &processes{
		waiters: map[int]chan syscall.WaitStatus{},
		exited:  map[int]exitStatus{},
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
				now := time.Now()
				for pid, e := range p.exited {
					if now.Sub(e.at) > staleExit {
						delete(p.exited, pid)
					}
				}
				p.exited[pid] = exitStatus{status, now}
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
	if e, ok := p.exited[pid]; ok && time.Since(e.at) <= staleExit {
		delete(p.exited, pid)
		ch <- e.status
	} else {
		delete(p.exited, pid)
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

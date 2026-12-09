//go:build linux

package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// consoleTimeout is how long crun may take to send a terminal once it is
// done.
const consoleTimeout = 5 * time.Second

// console is a terminal that the guest holds the master end of. The host may
// ask for a size before the terminal is there.
type console struct {
	mu     sync.Mutex
	master *os.File
	size   *unix.Winsize
}

// resize sets the size of the terminal, now or once it is there.
func (c *console) resize(height, width uint16) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.size = &unix.Winsize{Row: height, Col: width}
	c.apply()
}

// setMaster gives the console its terminal.
func (c *console) setMaster(master *os.File) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.master = master
	c.apply()
}

// apply sets the size of the terminal, if both are there. c.mu is held.
func (c *console) apply() {
	if c.master == nil || c.size == nil {
		return
	}
	// Fd would make the file blocking, and end its deadlines.
	rc, err := c.master.SyscallConn()
	if err == nil {
		ctlErr := rc.Control(func(fd uintptr) {
			err = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, c.size)
		})
		err = errors.Join(ctlErr, err)
	}
	if err != nil && !errors.Is(err, os.ErrClosed) {
		fmt.Fprintln(os.Stderr, "krun-init: resizing a terminal:", err)
	}
}

// consoleSocket is the socket that crun sends the master end of a new
// terminal to, with --console-socket.
type consoleSocket struct {
	path string
	l    *net.UnixListener
}

func newConsoleSocket(path string) (*consoleSocket, error) {
	_ = os.Remove(path)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	return &consoleSocket{path: path, l: l}, nil
}

// close ends a receive that waits.
func (s *consoleSocket) close() {
	s.l.Close()
	_ = os.Remove(s.path)
}

// receive waits for crun to send a terminal.
func (s *consoleSocket) receive() (*os.File, error) {
	conn, err := s.l.AcceptUnix()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(consoleTimeout)); err != nil {
		return nil, err
	}
	buf := make([]byte, 4096)
	oob := make([]byte, unix.CmsgSpace(4))
	_, oobn, flags, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return nil, err
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return nil, err
	}
	var fds []int
	for i := range msgs {
		rights, err := unix.ParseUnixRights(&msgs[i])
		if err == nil {
			fds = append(fds, rights...)
		}
	}
	// Descriptors that did not fit are lost: there were too many.
	if len(fds) != 1 || flags&unix.MSG_CTRUNC != 0 {
		for _, fd := range fds {
			unix.Close(fd)
		}
		return nil, errors.New("crun did not send exactly one descriptor for a terminal")
	}
	unix.CloseOnExec(fds[0])
	// Non-blocking, so that reads can have a deadline.
	if err := unix.SetNonblock(fds[0], true); err != nil {
		unix.Close(fds[0])
		return nil, err
	}
	return os.NewFile(uintptr(fds[0]), "console"), nil
}

// createTerminal runs a crun command with --console-socket, and returns the
// terminal that crun creates.
func (c *container) createTerminal(path string, args ...string) (*os.File, error) {
	sock, err := newConsoleSocket(path)
	if err != nil {
		return nil, err
	}
	defer sock.close()
	type result struct {
		f   *os.File
		err error
	}
	received := make(chan result, 1)
	go func() {
		f, err := sock.receive()
		received <- result{f, err}
	}()
	args = append(args[:1:1], append([]string{"--console-socket", path}, args[1:]...)...)
	if err := c.crun(devNull(), args...); err != nil {
		sock.close()
		if r := <-received; r.f != nil {
			r.f.Close()
		}
		return nil, err
	}
	select {
	case r := <-received:
		if r.err != nil {
			return nil, fmt.Errorf("receiving the terminal from crun: %w", r.err)
		}
		return r.f, nil
	case <-time.After(consoleTimeout):
		sock.close()
		if r := <-received; r.f != nil {
			r.f.Close()
		}
		return nil, errors.New("crun sent no terminal")
	}
}

// relayTerminal sends the output of a terminal to a stream of the host until
// the processes that have the terminal are gone, and copies the input from a
// stream, if any, to the terminal.
func relayTerminal(master, stdout, stdin *os.File, w *window, output *sync.WaitGroup) *relay {
	r := relayOutput(master, stdout, w, output)
	if stdin != nil {
		go func() {
			// The terminal stays open for the next client of the host.
			_, _ = io.Copy(master, stdin)
			stdin.Close()
		}()
	}
	return r
}

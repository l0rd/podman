//go:build linux

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/moby/sys/user"
	spec "github.com/opencontainers/runtime-spec/specs-go"
	"go.podman.io/common/pkg/capabilities"
	"go.podman.io/podman/v6/pkg/krun"
	"golang.org/x/sys/unix"
)

// execDir holds the files of exec sessions while their commands start.
const execDir = runDir + "/exec"

// drainTimeout is how long the output of a command that exited may stay idle
// before the guest stops reading it.
const drainTimeout = 200 * time.Millisecond

// session is an exec session: a command that runs in the container for the
// host, with streams of its own.
type session struct {
	ctr      *container
	id       string
	terminal bool
	cfg      *krun.ExecConfig

	mu      sync.Mutex // protects writes to control
	control *os.File
	stdin   *os.File
	stdout  *os.File
	stderr  *os.File
	console console
	// windows are the credit of the output, which krunmon exec grants once
	// it reads the streams.
	windows map[string]*window
	relays  []*relay
	output  sync.WaitGroup
}

// exec runs a command in the container for an exec session. It returns once
// the streams of the session are open, and the command runs on.
func (c *container) exec(req krun.Request) error {
	if req.Config == nil || !validID(req.Session) {
		return errors.New("invalid exec request")
	}
	s := &session{
		ctr:      c,
		id:       req.Session,
		terminal: req.Terminal,
		cfg:      req.Config,
		windows: map[string]*window{
			krun.StreamStdout: newWindow(0),
			krun.StreamStderr: newWindow(0),
		},
	}
	if err := s.dial(req.Stdin); err != nil {
		s.closeStreams()
		return fmt.Errorf("opening the streams of exec session %s: %w", s.id, err)
	}
	go s.run()
	return nil
}

func validID(id string) bool {
	return id != "" && !strings.ContainsFunc(id, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	})
}

// dial opens the streams of the session, which krunmon expects all.
func (s *session) dial(stdin bool) error {
	open := func(f **os.File, stream string) error {
		var err error
		*f, err = dial(stream + " " + s.id)
		return err
	}
	if err := open(&s.control, krun.StreamExecControl); err != nil {
		return err
	}
	if err := open(&s.stdout, krun.StreamExecStdout); err != nil {
		return err
	}
	if !s.terminal {
		if err := open(&s.stderr, krun.StreamExecStderr); err != nil {
			return err
		}
	}
	if stdin {
		return open(&s.stdin, krun.StreamExecStdin)
	}
	return nil
}

func (s *session) closeStreams() {
	for _, f := range []*os.File{s.control, s.stdin, s.stdout, s.stderr} {
		if f != nil {
			f.Close()
		}
	}
}

func (s *session) send(event krun.Event) {
	b, err := json.Marshal(event)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.control.Write(append(b, '\n'))
}

// run runs the command, and tells the host how it went.
func (s *session) run() {
	defer s.closeStreams()
	defer s.closeWindows()
	pid, exited, err := s.start()
	if err != nil {
		s.send(krun.Event{Event: krun.EventFailed, Error: err.Error()})
		return
	}
	s.send(krun.Event{Event: krun.EventStarted})
	done := make(chan struct{})
	go s.serve(pid, done)
	status := <-exited
	close(done)
	s.drain()
	s.send(krun.Event{Event: krun.EventExited, Code: exitCode(status)})
}

// start starts the command, and returns its PID and a channel that gets its
// status when it exits.
func (s *session) start() (int, <-chan syscall.WaitStatus, error) {
	process, err := s.ctr.execProcess(s.cfg, s.terminal)
	if err != nil {
		return 0, nil, err
	}
	b, err := json.Marshal(process)
	if err != nil {
		return 0, nil, err
	}
	if err := os.MkdirAll(execDir, 0o700); err != nil {
		return 0, nil, err
	}
	processFile := filepath.Join(execDir, s.id+".json")
	pidFile := filepath.Join(execDir, s.id+".pid")
	defer os.Remove(processFile)
	defer os.Remove(pidFile)
	if err := os.WriteFile(processFile, b, 0o600); err != nil {
		return 0, nil, err
	}

	args := []string{"exec", "--process", processFile, "--detach", "--pid-file", pidFile, containerID}
	if s.terminal {
		master, err := s.ctr.createTerminal(filepath.Join(execDir, s.id+".sock"), args...)
		if err != nil {
			return 0, nil, err
		}
		s.console.setMaster(master)
		s.relays = []*relay{relayTerminal(master, s.stdout, s.stdin, s.windows[krun.StreamStdout], &s.output)}
	} else {
		files, done, err := s.pipes()
		if err != nil {
			return 0, nil, err
		}
		err = s.ctr.crun(files, args...)
		done()
		if err != nil {
			return 0, nil, err
		}
	}
	pid, err := readPid(pidFile)
	if err != nil {
		return 0, nil, fmt.Errorf("reading the PID of the command: %w", err)
	}
	return pid, s.ctr.procs.wait(pid), nil
}

// pipes connects the command with the streams of the session. The returned
// function closes the ends of the command, once crun has them.
func (s *session) pipes() (files [3]uintptr, done func(), retErr error) {
	var toClose []*os.File
	done = func() {
		for _, f := range toClose {
			f.Close()
		}
	}
	defer func() {
		if retErr != nil {
			done()
		}
	}()

	if s.stdin != nil {
		r, w, err := os.Pipe()
		if err != nil {
			return files, nil, err
		}
		toClose = append(toClose, r)
		files[0] = r.Fd()
		go func() {
			_, _ = io.Copy(w, s.stdin)
			w.Close()
		}()
	} else {
		f, err := os.Open(os.DevNull)
		if err != nil {
			return files, nil, err
		}
		toClose = append(toClose, f)
		files[0] = f.Fd()
	}
	for i, name := range []string{krun.StreamStdout, krun.StreamStderr} {
		r, w, err := os.Pipe()
		if err != nil {
			return files, nil, err
		}
		toClose = append(toClose, w)
		files[i+1] = w.Fd()
		stream := s.stdout
		if name == krun.StreamStderr {
			stream = s.stderr
		}
		s.relays = append(s.relays, relayOutput(r, stream, s.windows[name], &s.output))
	}
	return files, done, nil
}

// drain waits for the output of the command that exited, until it stays idle:
// processes that it left behind may keep it open.
func (s *session) drain() {
	for _, r := range s.relays {
		r.drain()
	}
	s.output.Wait()
}

func (s *session) closeWindows() {
	for _, w := range s.windows {
		w.close()
	}
}

// serve handles the requests of the host until it goes away, which ends the
// command if it still runs.
func (s *session) serve(pid int, done <-chan struct{}) {
	running := func() bool {
		select {
		case <-done:
			return false
		default:
			return true
		}
	}
	sc := bufio.NewScanner(s.control)
	for sc.Scan() {
		var req krun.Request
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		switch req.Op {
		case krun.OpKill:
			if running() {
				_ = unix.Kill(pid, unix.Signal(req.Signal))
			}
		case krun.OpResize:
			s.console.resize(req.Height, req.Width)
		case krun.OpCredit:
			if w := s.windows[req.Stream]; w != nil {
				w.grant(req.Bytes)
			}
		}
	}
	// The output has nowhere to go.
	s.closeWindows()
	if running() {
		_ = unix.Kill(pid, unix.SIGKILL)
	}
}

// execProcess returns the process of an exec session, with what depends on
// its user, as libpod sets it on Linux.
func (c *container) execProcess(cfg *krun.ExecConfig, terminal bool) (*spec.Process, error) {
	p := cfg.Process
	if len(p.Args) == 0 {
		return nil, errors.New("no command to run")
	}
	p.Terminal = terminal
	paths, err := userFiles(c.config)
	if err != nil {
		return nil, err
	}
	execUser, err := user.GetExecUserPath(cfg.User, nil, paths["/etc/passwd"], paths["/etc/group"])
	if err != nil {
		return nil, fmt.Errorf("looking up user %q: %w", cfg.User, err)
	}
	// The additional groups always have the primary one, and those that the
	// container was given.
	gids := []uint32{uint32(execUser.Gid)}
	for _, gid := range execUser.Sgids {
		gids = append(gids, uint32(gid))
	}
	if len(c.cfg.Groups) > 0 {
		groups, err := user.GetAdditionalGroupsPath(c.cfg.Groups, paths["/etc/group"])
		if err != nil {
			return nil, fmt.Errorf("looking up groups %v: %w", c.cfg.Groups, err)
		}
		for _, gid := range groups {
			gids = append(gids, uint32(gid))
		}
	}
	slices.Sort(gids)
	p.User = spec.User{
		UID:            uint32(execUser.Uid),
		GID:            uint32(execUser.Gid),
		AdditionalGids: slices.Compact(gids),
		Umask:          p.User.Umask,
	}
	if !slices.ContainsFunc(p.Env, func(env string) bool { return strings.HasPrefix(env, "HOME=") }) {
		home := execUser.Home
		if home == "" {
			home = "/"
		}
		p.Env = append(p.Env, "HOME="+home)
	}
	if err := execCapabilities(&p, c.config.Process.Capabilities, cfg.Privileged, execUser.Uid == 0, cfg.User == c.cfg.User); err != nil {
		return nil, err
	}
	return &p, nil
}

// execCapabilities sets the capabilities of the process of an exec session
// from those of the container, as libpod does on Linux: root gets all that
// the container may have, the user of the container what it has, and other
// users keep those of the container's process.
func execCapabilities(p *spec.Process, ctrCaps *spec.LinuxCapabilities, privileged, root, ctrUser bool) error {
	var ctr spec.LinuxCapabilities
	if ctrCaps != nil {
		ctr = *ctrCaps
	}
	caps := &spec.LinuxCapabilities{}
	if p.Capabilities != nil {
		*caps = *p.Capabilities
	}
	p.Capabilities = caps
	if privileged {
		all, err := capabilities.BoundingSet()
		if err != nil {
			return err
		}
		caps.Bounding = all
	} else {
		caps.Bounding = ctr.Bounding
	}
	// They only matter for users other than root.
	caps.Inheritable = []string{}
	switch {
	case root:
		caps.Effective = caps.Bounding
		caps.Permitted = caps.Bounding
	case ctrUser:
		caps.Effective = ctr.Effective
		caps.Inheritable = ctr.Effective
		caps.Permitted = ctr.Effective
		caps.Ambient = ctr.Effective
	}
	return nil
}

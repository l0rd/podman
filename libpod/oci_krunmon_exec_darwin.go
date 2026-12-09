//go:build !remote

package libpod

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	spec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/sirupsen/logrus"
	"go.podman.io/common/pkg/resize"
	"go.podman.io/podman/v6/libpod/define"
	"go.podman.io/podman/v6/pkg/errorhandling"
	"go.podman.io/podman/v6/pkg/krun"
)

// krunmonExecConfig is the file in the bundle of an exec session with the
// command for the guest.
const krunmonExecConfig = "exec-config.json"

// ExecContainer runs a command in a running container, and attaches to it.
// "krunmon exec" stands for the command on the host, and follows the protocol
// of "conmon --exec", so that the attach code of conmon works as it is.
func (r *KrunmonOCIRuntime) ExecContainer(c *Container, sessionID string, options *ExecOptions, streams *define.AttachStreams, newSize *resize.TerminalSize) (int, chan error, error) {
	attachStdin := true
	if streams != nil {
		attachStdin = streams.AttachInput
	}
	execCmd, pipes, err := r.startExec(c, sessionID, options, attachStdin)
	if err != nil {
		return -1, nil, err
	}
	// The start and attach pipes are for the attach goroutine.
	defer func() {
		if !pipes.syncClosed {
			errorhandling.CloseQuiet(pipes.syncPipe)
			pipes.syncClosed = true
		}
	}()

	// Nobody reads it if the command does not start.
	attachChan := make(chan error, 1)
	go func() {
		// attachToExec closes the start and attach pipes.
		attachChan <- c.attachToExec(streams, options.DetachKeys, sessionID, pipes.startPipe, pipes.attachPipe, newSize)
		close(attachChan)
	}()

	if err := execCmd.Wait(); err != nil {
		return -1, nil, fmt.Errorf("running krunmon exec: %w", err)
	}
	pid, err := readKrunmonExecPipe(pipes.syncPipe)
	return pid, attachChan, err
}

// ExecContainerHTTP is not implemented yet: there is no API service on
// darwin yet.
func (r *KrunmonOCIRuntime) ExecContainerHTTP(_ *Container, _ string, _ *ExecOptions, _ *http.Request, _ http.ResponseWriter,
	_ *HTTPAttachStreams, _ <-chan bool, _ chan<- bool, _ <-chan bool, _ *resize.TerminalSize,
) (int, chan error, error) {
	return -1, nil, errKrunNotImplemented("running commands in a container over HTTP")
}

// ExecContainerDetached runs a command in a running container, without
// attaching to it.
func (r *KrunmonOCIRuntime) ExecContainerDetached(ctr *Container, sessionID string, options *ExecOptions, stdin bool) (int, error) {
	execCmd, pipes, err := r.startExec(ctr, sessionID, options, stdin)
	if err != nil {
		return -1, err
	}
	defer pipes.cleanup()

	// krunmon exec is ready for a client. There is none, but it may go on.
	if _, err := readConmonPipeData(r.Name(), pipes.attachPipe, ""); err != nil {
		return -1, err
	}
	if err := writeConmonPipeData(pipes.startPipe); err != nil {
		return -1, err
	}
	if err := execCmd.Wait(); err != nil {
		return -1, fmt.Errorf("running krunmon exec: %w", err)
	}
	return readKrunmonExecPipe(pipes.syncPipe)
}

// ExecAttachResize resizes the terminal of an exec session.
func (r *KrunmonOCIRuntime) ExecAttachResize(ctr *Container, sessionID string, newSize resize.TerminalSize) error {
	return r.conmon.ExecAttachResize(ctr, sessionID, newSize)
}

// ExecStopContainer stops an exec session: krunmon exec passes the signals
// on to the command.
func (r *KrunmonOCIRuntime) ExecStopContainer(ctr *Container, sessionID string, timeout uint) error {
	return r.conmon.ExecStopContainer(ctr, sessionID, timeout)
}

// ExecUpdateStatus returns whether an exec session still runs, which is
// whether its krunmon exec does.
func (r *KrunmonOCIRuntime) ExecUpdateStatus(ctr *Container, sessionID string) (bool, error) {
	return r.conmon.ExecUpdateStatus(ctr, sessionID)
}

// ExecAttachSocketPath is the path of the attach socket of an exec session.
func (r *KrunmonOCIRuntime) ExecAttachSocketPath(ctr *Container, sessionID string) (string, error) {
	return r.conmon.ExecAttachSocketPath(ctr, sessionID)
}

// startExec starts the krunmon exec of a session. It sends the first byte on
// the start pipe, as conmon gets it once it is in its cgroup, and krunmon exec
// then waits for the second one.
func (r *KrunmonOCIRuntime) startExec(c *Container, sessionID string, options *ExecOptions, attachStdin bool) (_ *exec.Cmd, _ *execPipes, retErr error) {
	if options == nil {
		return nil, nil, fmt.Errorf("must provide an ExecOptions struct to ExecContainer: %w", define.ErrInvalidArg)
	}
	if len(options.Cmd) == 0 {
		return nil, nil, fmt.Errorf("must provide a command to execute: %w", define.ErrInvalidArg)
	}
	if sessionID == "" {
		return nil, nil, fmt.Errorf("must provide a session ID for exec: %w", define.ErrEmptyID)
	}
	if options.PreserveFDs > 0 || len(options.PreserveFD) > 0 {
		return nil, nil, errKrunNotImplemented("passing file descriptors to a command")
	}
	configPath, err := writeKrunExecConfig(c, sessionID, options)
	if err != nil {
		return nil, nil, err
	}

	// Pipes, as macOS has no SOCK_SEQPACKET for newPipe.
	pipes := new(execPipes)
	var childFiles []*os.File
	defer func() {
		for _, f := range childFiles {
			errorhandling.CloseQuiet(f)
		}
		if retErr != nil {
			pipes.cleanup()
		}
	}()
	var childSync, childStart, childAttach *os.File
	if pipes.syncPipe, childSync, err = os.Pipe(); err != nil {
		return nil, nil, err
	}
	childFiles = append(childFiles, childSync)
	if childStart, pipes.startPipe, err = os.Pipe(); err != nil {
		return nil, nil, err
	}
	childFiles = append(childFiles, childStart)
	if pipes.attachPipe, childAttach, err = os.Pipe(); err != nil {
		return nil, nil, err
	}
	childFiles = append(childFiles, childAttach)

	bundle := c.execBundlePath(sessionID)
	args := []string{
		"exec",
		"-c", c.ID(),
		"-u", sessionID,
		"--run-dir", c.state.RunDir,
		"--bundle", bundle,
		"--exit-dir", c.execExitFileDir(sessionID),
		"--exec-config", configPath,
	}
	if options.Terminal {
		args = append(args, "-t")
	}
	if attachStdin {
		args = append(args, "-i")
	}
	if len(options.ExitCommand) > 0 {
		args = append(args, "--exit-command", options.ExitCommand[0])
		for _, arg := range options.ExitCommand[1:] {
			args = append(args, "--exit-command-arg", arg)
		}
		if options.ExitCommandDelay > 0 {
			args = append(args, "--exit-delay", strconv.FormatUint(uint64(options.ExitCommandDelay), 10))
		}
	}
	logrus.WithField("args", args).Debugf("running krunmon exec: %s", r.path)

	cmd := exec.Command(r.path, args...)
	cmd.Dir = bundle
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{childSync, childStart, childAttach}
	cmd.Env = append(os.Environ(), "_OCI_SYNCPIPE=3", "_OCI_STARTPIPE=4", "_OCI_ATTACHPIPE=5")
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("starting krunmon exec for container %s: %w", c.ID(), err)
	}
	if err := writeConmonPipeData(pipes.startPipe); err != nil {
		return nil, nil, err
	}
	return cmd, pipes, nil
}

// writeKrunExecConfig writes the command of an exec session for the guest,
// as prepareProcessExec writes it for the OCI runtime elsewhere, but for what
// depends on the user: only the guest can look the user up.
func writeKrunExecConfig(c *Container, sessionID string, options *ExecOptions) (string, error) {
	pspec := new(spec.Process)
	if err := JSONDeepCopy(c.config.Spec.Process, pspec); err != nil {
		return "", err
	}
	pspec.Args = options.Cmd
	pspec.Terminal = options.Terminal
	pspec.ConsoleSize = nil
	if options.Terminal && options.ConsoleSize != nil {
		pspec.ConsoleSize = &spec.Box{
			Height: uint(options.ConsoleSize.Height),
			Width:  uint(options.ConsoleSize.Width),
		}
	}
	for k, v := range options.Env {
		pspec.Env = append(pspec.Env, fmt.Sprintf("%s=%s", k, v))
	}
	manager, err := c.runtime.SecretsManager()
	if err != nil {
		return "", err
	}
	for name, secr := range c.config.EnvSecrets {
		_, data, err := manager.LookupSecretData(secr.Name)
		if err != nil {
			return "", err
		}
		pspec.Env = append(pspec.Env, fmt.Sprintf("%s=%s", name, string(data)))
	}
	if options.Cwd != "" {
		pspec.Cwd = options.Cwd
	}
	pspec.User = spec.User{}
	if c.config.Umask != "" {
		umask, err := c.umask()
		if err != nil {
			return "", err
		}
		pspec.User.Umask = &umask
	}
	user := options.User
	if user == "" {
		user = c.config.User
	}
	path := filepath.Join(c.execBundlePath(sessionID), krunmonExecConfig)
	return path, writeJSON(path, krun.ExecConfig{
		Process:    *pspec,
		User:       user,
		Privileged: options.Privileged,
	})
}

// readKrunmonExecPipe reads what krunmon exec reports on the sync pipe: the
// PID that stands for the command, or why it did not start.
func readKrunmonExecPipe(pipe *os.File) (int, error) {
	var si struct {
		Data    int    `json:"data"`
		Message string `json:"message,omitempty"`
	}
	b, err := bufio.NewReader(pipe).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return -1, err
	}
	if err := json.Unmarshal(b, &si); err != nil {
		return -1, fmt.Errorf("krunmon exec bytes %q: %w", string(b), err)
	}
	if si.Data < 0 {
		return -1, krunmonRuntimeError(si.Message)
	}
	return si.Data, nil
}

// krunmonRuntimeError returns the error of a message of krunmon. Those of
// crun in the guest are the errors that crun gives elsewhere, which say for
// example that a command was not found.
func krunmonRuntimeError(msg string) error {
	if rest, ok := strings.CutPrefix(msg, "crun: "); ok {
		return getOCIRuntimeError("crun", rest)
	}
	return getOCIRuntimeError(krunmonRuntimeName, msg)
}

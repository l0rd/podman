//go:build !remote

package libpod

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	spec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/sirupsen/logrus"
	"go.podman.io/common/pkg/config"
	"go.podman.io/common/pkg/resize"
	"go.podman.io/podman/v6/libpod/define"
	"go.podman.io/podman/v6/pkg/errorhandling"
	"go.podman.io/podman/v6/pkg/krun"
	"go.podman.io/podman/v6/pkg/specgenutil"
	"go.podman.io/podman/v6/pkg/util"
	"go.podman.io/podman/v6/utils"
	"go.podman.io/storage/drivers/ext4img"
	"golang.org/x/sys/unix"
)

const (
	// Files in the run directory of a container.
	krunmonCtlSocket    = "ctl.sock"
	krunmonAttachSocket = "attach"
	krunmonVMConfig     = "krunmon.json"
	krunmonGuestDir     = "guest"

	// krunmonStartTimeout is how long to wait for a container to start. It
	// is longer than krunmon waits for the guest.
	krunmonStartTimeout = 90 * time.Second
	// krunmonRequestTimeout is how long to wait for other requests.
	krunmonRequestTimeout = 10 * time.Second

	// maxDisks is how many disks fit in a VM, next to the other devices.
	// libkrun on arm64 has one interrupt line for each device.
	maxDisks = 120

	// The size of a VM without limits.
	defaultVMCPUs      = 1
	defaultVMMemoryMiB = 512
	// vmMemoryOverheadMiB is what the guest kernel, init and crun need on
	// top of the memory limit of a container.
	vmMemoryOverheadMiB = 64
	minVMMemoryMiB      = 128

	mib = 1024 * 1024
)

// KrunmonOCIRuntime runs each container in a microVM of its own. A krunmon
// process per container owns the VM and does what conmon does elsewhere. crun
// runs the container in the guest.
type KrunmonOCIRuntime struct {
	path   string
	config *config.Config
	// conmon is never run. It holds the code and paths that are the same
	// for conmon and krunmon.
	conmon *ConmonOCIRuntime
}

var _ OCIRuntime = (*KrunmonOCIRuntime)(nil)

func newKrunmonOCIRuntime(cfg *config.Config) (*KrunmonOCIRuntime, error) {
	path, err := cfg.FindHelperBinary(krunmonRuntimeName, false)
	if err != nil {
		return nil, err
	}
	r := &KrunmonOCIRuntime{
		path:   path,
		config: cfg,
		conmon: &ConmonOCIRuntime{
			name:       krunmonRuntimeName,
			path:       path,
			conmonPath: path,
			tmpDir:     cfg.Engine.TmpDir,
			exitsDir:   filepath.Join(cfg.Engine.TmpDir, "exits"),
			persistDir: filepath.Join(cfg.Engine.TmpDir, "persist"),
		},
	}
	for _, dir := range []string{r.conmon.exitsDir, r.conmon.persistDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("creating OCI runtime directory: %w", err)
		}
	}
	return r, nil
}

func errKrunNotImplemented(what string) error {
	return fmt.Errorf("%s on darwin: %w", what, define.ErrNotImplemented)
}

// Name returns the name of the runtime.
func (r *KrunmonOCIRuntime) Name() string {
	return krunmonRuntimeName
}

// Path returns the path of krunmon.
func (r *KrunmonOCIRuntime) Path() string {
	return r.path
}

// checkSupported returns an error if the container needs something that is
// not implemented.
func (r *KrunmonOCIRuntime) checkSupported(ctr *Container) error {
	switch {
	case ctr.Terminal():
		return errKrunNotImplemented("containers with a terminal")
	case ctr.config.Rootfs != "":
		return errKrunNotImplemented("containers with a root filesystem on the host")
	case ctr.config.Pod != "":
		return errKrunNotImplemented("containers in a pod")
	case len(ctr.config.IDMappings.UIDMap) != 0 || len(ctr.config.IDMappings.GIDMap) != 0:
		return errKrunNotImplemented("user namespaces")
	case ctr.config.PreserveFDs != 0 || len(ctr.config.PreserveFD) != 0:
		return errKrunNotImplemented("passing file descriptors to a container")
	case len(ctr.config.NamedVolumes) != 0 || len(ctr.config.OverlayVolumes) != 0 || len(ctr.config.ImageVolumes) != 0 || len(ctr.config.ArtifactVolumes) != 0:
		return errKrunNotImplemented("volumes")
	case ctr.config.CreateNetNS || ctr.config.NetNsCtr != "" || ctr.HostNetwork():
		return errKrunNotImplemented("container networks other than none")
	}
	return nil
}

// CreateContainer starts krunmon, which waits for the container to be started.
// There is no VM until then.
func (r *KrunmonOCIRuntime) CreateContainer(ctr *Container, restoreOptions *ContainerCheckpointOptions) (int64, error) {
	if restoreOptions != nil {
		return 0, fmt.Errorf("restoring containers on darwin: %w", errors.ErrUnsupported)
	}
	if err := r.checkSupported(ctr); err != nil {
		return 0, err
	}
	if _, err := r.readSpec(ctr); err != nil {
		return 0, err
	}

	args, err := r.krunmonArgs(ctr)
	if err != nil {
		return 0, err
	}
	logrus.WithField("args", args).Debugf("running krunmon: %s", r.path)

	parentSyncPipe, childSyncPipe, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	defer errorhandling.CloseQuiet(parentSyncPipe)

	cmd := exec.Command(r.path, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{childSyncPipe}
	// The exit command must use this engine too, whatever selected it.
	cmd.Env = append(os.Environ(), "_OCI_SYNCPIPE=3", "CONTAINER_HOST=krun://")
	err = cmd.Start()
	childSyncPipe.Close()
	if err != nil {
		return 0, fmt.Errorf("starting krunmon: %w", err)
	}
	// krunmon goes on in the background.
	if err := cmd.Wait(); err != nil {
		return 0, fmt.Errorf("krunmon failed: %w", err)
	}
	pid, err := readConmonPipeData(krunmonRuntimeName, parentSyncPipe, "")
	if err != nil {
		return 0, err
	}
	// The process of the container is only visible in the guest. krunmon
	// lives as long.
	ctr.state.PID = pid
	ctr.state.ConmonPID = pid
	if ctr.config.ConmonPidFile != "" {
		if err := os.WriteFile(ctr.config.ConmonPidFile, []byte(strconv.Itoa(pid)), 0o644); err != nil {
			logrus.Warnf("Writing conmon pid file of container %s: %v", ctr.ID(), err)
		}
	}
	return 0, nil
}

func (r *KrunmonOCIRuntime) krunmonArgs(ctr *Container) ([]string, error) {
	persistDir := filepath.Join(r.conmon.persistDir, ctr.ID())
	if err := os.MkdirAll(persistDir, 0o750); err != nil {
		return nil, err
	}
	pidfile := ctr.config.PidFile
	if pidfile == "" {
		pidfile = filepath.Join(ctr.state.RunDir, "pidfile")
	}
	args := []string{
		"-c", ctr.ID(),
		"-p", pidfile,
		"--run-dir", ctr.state.RunDir,
		"--vm-config", r.vmConfigPath(ctr),
		"--exit-dir", r.conmon.exitsDir,
		"--persist-dir", persistDir,
	}

	switch ctr.LogDriver() {
	case "", define.KubernetesLogging, define.JSONLogging:
		args = append(args, "-l", define.KubernetesLogging+":"+ctr.LogPath())
	case define.NoLogging:
		args = append(args, "-l", define.NoLogging)
	case define.PassthroughLogging:
		args = append(args, "-l", define.PassthroughLogging)
	default:
		return nil, errKrunNotImplemented(fmt.Sprintf("log driver %q", ctr.LogDriver()))
	}
	logTag, logLabels, err := r.conmon.getLogData(ctr)
	if err != nil {
		return nil, err
	}
	if len(logLabels) > 0 {
		return nil, errors.New("log labels can only be used with journald log driver")
	}
	if logTag != "" {
		args = append(args, "--log-tag", logTag)
	}
	if size := ctr.LogSizeMax(); size > 0 {
		args = append(args, "--log-size-max", strconv.FormatInt(size, 10))
		if ctr.LogRotate() {
			args = append(args, "--log-max-files", strconv.FormatUint(uint64(max(ctr.LogMaxFiles(), 1)), 10))
		}
	}
	if ctr.config.Stdin {
		args = append(args, "-i")
	}
	if ctr.config.Timeout > 0 {
		args = append(args, "--timeout", strconv.FormatUint(uint64(ctr.config.Timeout), 10))
	}

	exitCommand, err := specgenutil.CreateExitCommandArgs(ctr.runtime.storageConfig, ctr.runtime.config, ctr.runtime.syslog || logrus.IsLevelEnabled(logrus.DebugLevel), ctr.AutoRemove(), ctr.AutoRemoveImage(), false)
	if err != nil {
		return nil, err
	}
	args = append(args, "--exit-command", exitCommand[0])
	for _, arg := range append(exitCommand[1:], ctr.ID()) {
		args = append(args, "--exit-command-arg="+arg)
	}
	return args, nil
}

func (r *KrunmonOCIRuntime) vmConfigPath(ctr *Container) string {
	return filepath.Join(ctr.state.RunDir, krunmonVMConfig)
}

// StartContainer boots the VM and waits until the container runs in it.
func (r *KrunmonOCIRuntime) StartContainer(ctr *Container) error {
	guestDir := filepath.Join(ctr.state.RunDir, krunmonGuestDir)
	layers, disks, err := r.disks(ctr)
	if err != nil {
		return err
	}
	if err := r.writeGuestDir(ctr, guestDir, layers); err != nil {
		return fmt.Errorf("preparing the guest of container %s: %w", ctr.ID(), err)
	}
	kernel, err := krunDataFile(r.config, kernelFile)
	if err != nil {
		return err
	}
	initramfs, err := krunDataFile(r.config, initramfsFile)
	if err != nil {
		return err
	}
	cpus, memory := vmSize(ctr.config.Spec)
	if err := writeJSON(r.vmConfigPath(ctr), krun.VMConfig{
		Kernel:    kernel,
		Initramfs: initramfs,
		CPUs:      cpus,
		MemoryMiB: memory,
		Disks:     disks,
		Shares:    []krun.Share{{Tag: krun.ShareTag, Path: guestDir, ReadOnly: true}},
	}); err != nil {
		return err
	}

	if err := r.request(ctr, krunmonRequest{Op: "start"}, krunmonStartTimeout); err != nil {
		// krunmon is of no use any more, so the container must be created
		// again before the next attempt.
		if err := r.DeleteContainer(ctr); err != nil {
			logrus.Errorf("Ending krunmon of container %s: %v", ctr.ID(), err)
		}
		ctr.state.State = define.ContainerStateConfigured
		ctr.state.PID = 0
		ctr.state.ConmonPID = 0
		if err := ctr.save(); err != nil {
			logrus.Errorf("Saving container %s state: %v", ctr.ID(), err)
		}

		var refused krunmonError
		if errors.As(err, &refused) && strings.HasPrefix(string(refused), "crun: ") {
			return getOCIRuntimeError("crun", strings.TrimPrefix(string(refused), "crun: "))
		}
		return fmt.Errorf("starting container %s: %w", ctr.ID(), err)
	}
	ctr.state.StartedTime = time.Now()
	return nil
}

// vmSize returns the number of CPUs and the memory in MiB of the VM for a
// container. The limits themselves are enforced in the guest.
func vmSize(s *spec.Spec) (cpus uint, memory uint64) {
	cpus, memory = defaultVMCPUs, defaultVMMemoryMiB
	if s.Linux == nil || s.Linux.Resources == nil {
		return cpus, memory
	}
	if cpu := s.Linux.Resources.CPU; cpu != nil && cpu.Quota != nil && *cpu.Quota > 0 && cpu.Period != nil && *cpu.Period > 0 {
		period := *cpu.Period
		cpus = uint((uint64(*cpu.Quota) + period - 1) / period)
		cpus = min(cpus, uint(runtime.NumCPU()))
	}
	if mem := s.Linux.Resources.Memory; mem != nil && mem.Limit != nil && *mem.Limit > 0 {
		memory = (uint64(*mem.Limit)+mib-1)/mib + vmMemoryOverheadMiB
		memory = max(memory, minVMMemoryMiB)
	}
	return cpus, memory
}

// disks returns the disks of the VM, and the IDs of those that are image
// layers, bottom first.
func (r *KrunmonOCIRuntime) disks(ctr *Container) ([]string, []krun.Disk, error) {
	storageCtr, err := ctr.runtime.store.Container(ctr.ID())
	if err != nil {
		return nil, nil, err
	}
	driver, err := ctr.runtime.store.GraphDriver()
	if err != nil {
		return nil, nil, err
	}
	if driver.String() != defaultGraphDriver {
		return nil, nil, fmt.Errorf("containers need the graph driver %s, not %s: %w", defaultGraphDriver, driver.String(), errors.ErrUnsupported)
	}
	metadata, err := driver.Metadata(storageCtr.LayerID)
	if err != nil {
		return nil, nil, err
	}
	upper := metadata[ext4img.MetadataUpper]
	if upper == "" {
		return nil, nil, fmt.Errorf("container %s has no writable disk: %w", ctr.ID(), define.ErrInternal)
	}

	var ids []string
	var disks []krun.Disk
	if lower := metadata[ext4img.MetadataLowerImages]; lower != "" {
		images := strings.Split(lower, ":") // the top one first
		slices.Reverse(images)
		for i, image := range images {
			id := fmt.Sprintf("layer%d", i)
			ids = append(ids, id)
			disks = append(disks, krun.Disk{ID: id, Path: image, ReadOnly: true})
		}
	}
	disks = append(disks, krun.Disk{ID: "upper", Path: upper})
	if len(disks) > maxDisks {
		return nil, nil, errKrunNotImplemented(fmt.Sprintf("images with more than %d layers", maxDisks-1))
	}
	return ids, disks, nil
}

func (r *KrunmonOCIRuntime) readSpec(ctr *Container) (*spec.Spec, error) {
	b, err := os.ReadFile(filepath.Join(ctr.bundlePath(), "config.json"))
	if err != nil {
		return nil, err
	}
	var s spec.Spec
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("parsing the spec of container %s: %w", ctr.ID(), err)
	}
	for _, m := range s.Mounts {
		if isBindMount(m) && !r.ownedByLibpod(ctr, m.Source) {
			return nil, errKrunNotImplemented(fmt.Sprintf("mounting %s on %s", m.Source, m.Destination))
		}
	}
	return &s, nil
}

func isBindMount(m spec.Mount) bool {
	return m.Type == define.TypeBind || slices.Contains(m.Options, "bind") || slices.Contains(m.Options, "rbind")
}

// ownedByLibpod returns whether a path is in a directory of the container.
func (r *KrunmonOCIRuntime) ownedByLibpod(ctr *Container, path string) bool {
	for _, dir := range []string{ctr.state.RunDir, ctr.config.StaticDir} {
		if rel, err := filepath.Rel(dir, path); err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

// writeGuestDir prepares the only directory that the guest sees. It has copies,
// so it contains nothing that the guest does not need.
func (r *KrunmonOCIRuntime) writeGuestDir(ctr *Container, dir string, layers []string) error {
	s, err := r.readSpec(ctr)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	files := map[string]string{}
	for _, m := range s.Mounts {
		if _, ok := files[m.Source]; ok || !isBindMount(m) {
			continue
		}
		name := fmt.Sprintf("file%d", len(files))
		if err := copyForGuest(m.Source, filepath.Join(dir, name)); err != nil {
			return err
		}
		files[m.Source] = name
	}
	if err := writeJSON(filepath.Join(dir, krun.SpecFile), s); err != nil {
		return err
	}
	return writeJSON(filepath.Join(dir, krun.GuestConfigFile), krun.GuestConfig{
		Layers:        layers,
		Upper:         "upper",
		User:          ctr.config.User,
		Groups:        ctr.config.Groups,
		Passwd:        ctr.config.Passwd == nil || *ctr.config.Passwd,
		CreateWorkDir: ctr.config.CreateWorkingDir,
		Files:         files,
		Stdin:         ctr.config.Stdin,
	})
}

// copyForGuest copies a file or directory. The modes are kept.
func copyForGuest(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.Mkdir(target, info.Mode().Perm()|0o700)
		case info.Mode().IsRegular():
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if err := os.WriteFile(target, b, 0o600); err != nil {
				return err
			}
			return os.Chmod(target, info.Mode().Perm()|0o400)
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		default:
			return fmt.Errorf("%s is not a file or directory", path)
		}
	})
}

func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// krunmonRequest is a request to krunmon. See its src/protocol.rs.
type krunmonRequest struct {
	Op     string `json:"op"`
	Signal uint   `json:"signal,omitempty"`
	All    bool   `json:"all,omitempty"`
}

// krunmonError is an error that krunmon or the guest returned.
type krunmonError string

func (e krunmonError) Error() string {
	return string(e)
}

// request sends a request to the krunmon of a container. It returns an error
// that wraps ErrCtrStateInvalid if there is none.
func (r *KrunmonOCIRuntime) request(ctr *Container, req krunmonRequest, timeout time.Duration) error {
	conn, err := openUnixSocket(filepath.Join(ctr.state.RunDir, krunmonCtlSocket))
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ECONNREFUSED) {
			return fmt.Errorf("krunmon of container %s is not running: %w", ctr.ID(), define.ErrCtrStateInvalid)
		}
		return fmt.Errorf("connecting to krunmon of container %s: %w", ctr.ID(), err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil && !errors.Is(err, unix.EPIPE) {
		return fmt.Errorf("sending a request to krunmon of container %s: %w", ctr.ID(), err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, unix.ECONNRESET) {
			return fmt.Errorf("krunmon of container %s ended: %w", ctr.ID(), define.ErrCtrStateInvalid)
		}
		return fmt.Errorf("waiting for krunmon of container %s: %w", ctr.ID(), err)
	}
	var reply struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(line, &reply); err != nil {
		return fmt.Errorf("parsing a reply of krunmon of container %s: %w", ctr.ID(), err)
	}
	if reply.Error != "" {
		return krunmonError(reply.Error)
	}
	return nil
}

// KillContainer sends a signal to the container.
func (r *KrunmonOCIRuntime) KillContainer(ctr *Container, signal uint, all bool) error {
	logrus.Debugf("Sending signal %d to container %s", signal, ctr.ID())
	err := r.request(ctr, krunmonRequest{Op: "kill", Signal: signal, All: all}, krunmonRequestTimeout)
	if err == nil {
		return nil
	}
	if unix.Kill(ctr.state.PID, 0) == unix.ESRCH {
		err = define.ErrCtrStateInvalid
	}
	return fmt.Errorf("sending signal to container %s: %w", ctr.ID(), err)
}

// StopContainer stops a container, first with its stop signal, then with
// SIGKILL, and then by ending its VM.
// It is called from an unlocked container state in the stop() code path, so it
// must not modify the state.
func (r *KrunmonOCIRuntime) StopContainer(ctr *Container, timeout uint, all bool) error {
	pid := ctr.state.PID
	logrus.Debugf("Stopping container %s (krunmon PID %d)", ctr.ID(), pid)
	if pid == 0 || unix.Kill(pid, 0) == unix.ESRCH {
		return nil
	}

	type attempt struct {
		req  krunmonRequest
		wait time.Duration
	}
	attempts := []attempt{
		{krunmonRequest{Op: "kill", Signal: uint(unix.SIGKILL), All: all}, killContainerTimeout},
		{krunmonRequest{Op: "terminate"}, killContainerTimeout},
	}
	if timeout > 0 {
		stopSignal := ctr.config.StopSignal
		if stopSignal == 0 {
			stopSignal = uint(syscall.SIGTERM)
		}
		attempts = slices.Insert(attempts, 0, attempt{
			krunmonRequest{Op: "kill", Signal: stopSignal, All: all},
			time.Duration(util.ConvertTimeout(int(timeout))) * time.Second,
		})
	}
	var lastErr error
	for i, a := range attempts {
		lastErr = r.request(ctr, a.req, krunmonRequestTimeout)
		if lastErr != nil {
			if unix.Kill(pid, 0) == unix.ESRCH {
				return nil
			}
			if _, ok := errors.AsType[krunmonError](lastErr); ok {
				// Most likely the container just exited.
				a.wait = min(a.wait, time.Second)
			}
			logrus.Debugf("Stopping container %s: %v", ctr.ID(), lastErr)
		}
		err := waitPidStop(pid, a.wait)
		if err == nil {
			return nil
		}
		if lastErr == nil {
			lastErr = err
		}
		if i == 0 && timeout > 0 {
			logrus.Warnf("StopSignal %s failed to stop container %s in %d seconds, resorting to SIGKILL", unix.SignalName(syscall.Signal(a.req.Signal)), ctr.Name(), timeout)
		}
	}
	return fmt.Errorf("stopping container %s: %w", ctr.ID(), lastErr)
}

// DeleteContainer makes sure that krunmon is gone.
func (r *KrunmonOCIRuntime) DeleteContainer(ctr *Container) error {
	err := r.request(ctr, krunmonRequest{Op: "delete"}, krunmonRequestTimeout)
	if errors.Is(err, define.ErrCtrStateInvalid) {
		return nil
	}
	if _, ok := errors.AsType[krunmonError](err); ok {
		// It was started: end the VM.
		err = r.request(ctr, krunmonRequest{Op: "terminate"}, krunmonRequestTimeout)
		if errors.Is(err, define.ErrCtrStateInvalid) {
			return nil
		}
	}
	if err != nil {
		return err
	}
	if ctr.state.ConmonPID == 0 {
		return nil
	}
	return waitPidStop(ctr.state.ConmonPID, killContainerTimeout)
}

// PauseContainer is not implemented yet.
func (r *KrunmonOCIRuntime) PauseContainer(_ *Container) error {
	return errKrunNotImplemented("pausing containers")
}

// UnpauseContainer is not implemented yet.
func (r *KrunmonOCIRuntime) UnpauseContainer(_ *Container) error {
	return errKrunNotImplemented("unpausing containers")
}

// Attach attaches to a container.
func (r *KrunmonOCIRuntime) Attach(ctr *Container, params *AttachOptions) error {
	return r.conmon.Attach(ctr, params)
}

// HTTPAttach is not implemented yet.
func (r *KrunmonOCIRuntime) HTTPAttach(_ *Container, _ *http.Request, _ http.ResponseWriter, _ *HTTPAttachStreams, _ *string, _ <-chan bool, _ chan<- bool, _, _ bool) error {
	return errKrunNotImplemented("attaching over HTTP")
}

// AttachResize is not implemented yet.
func (r *KrunmonOCIRuntime) AttachResize(_ *Container, _ resize.TerminalSize) error {
	return errKrunNotImplemented("resizing a terminal")
}

var errKrunExec = errKrunNotImplemented("running commands in a container")

// ExecContainer is not implemented yet.
func (r *KrunmonOCIRuntime) ExecContainer(_ *Container, _ string, _ *ExecOptions, _ *define.AttachStreams, _ *resize.TerminalSize) (int, chan error, error) {
	return -1, nil, errKrunExec
}

// ExecContainerHTTP is not implemented yet.
func (r *KrunmonOCIRuntime) ExecContainerHTTP(_ *Container, _ string, _ *ExecOptions, _ *http.Request, _ http.ResponseWriter,
	_ *HTTPAttachStreams, _ <-chan bool, _ chan<- bool, _ <-chan bool, _ *resize.TerminalSize,
) (int, chan error, error) {
	return -1, nil, errKrunExec
}

// ExecContainerDetached is not implemented yet.
func (r *KrunmonOCIRuntime) ExecContainerDetached(_ *Container, _ string, _ *ExecOptions, _ bool) (int, error) {
	return -1, errKrunExec
}

// ExecAttachResize is not implemented yet.
func (r *KrunmonOCIRuntime) ExecAttachResize(_ *Container, _ string, _ resize.TerminalSize) error {
	return errKrunExec
}

// ExecStopContainer is not implemented yet.
func (r *KrunmonOCIRuntime) ExecStopContainer(_ *Container, _ string, _ uint) error {
	return errKrunExec
}

// ExecUpdateStatus is not implemented yet.
func (r *KrunmonOCIRuntime) ExecUpdateStatus(_ *Container, _ string) (bool, error) {
	return false, errKrunExec
}

// CheckpointContainer is not supported.
func (r *KrunmonOCIRuntime) CheckpointContainer(_ *Container, _ ContainerCheckpointOptions) (int64, error) {
	return 0, fmt.Errorf("checkpointing containers on darwin: %w", errors.ErrUnsupported)
}

// CheckConmonRunning returns whether the krunmon of a container runs.
func (r *KrunmonOCIRuntime) CheckConmonRunning(ctr *Container) (bool, error) {
	return r.conmon.CheckConmonRunning(ctr)
}

// SupportsCheckpoint returns false.
func (r *KrunmonOCIRuntime) SupportsCheckpoint() bool {
	return false
}

// SupportsJSONErrors returns false.
func (r *KrunmonOCIRuntime) SupportsJSONErrors() bool {
	return false
}

// SupportsNoCgroups returns false.
func (r *KrunmonOCIRuntime) SupportsNoCgroups() bool {
	return false
}

// SupportsKVM returns false: it is about KVM separation on a Linux host.
func (r *KrunmonOCIRuntime) SupportsKVM() bool {
	return false
}

// AttachSocketPath is the path of the attach socket of a container.
func (r *KrunmonOCIRuntime) AttachSocketPath(ctr *Container) (string, error) {
	if ctr == nil {
		return "", fmt.Errorf("must provide a valid container to get attach socket path: %w", define.ErrInvalidArg)
	}
	return filepath.Join(ctr.state.RunDir, krunmonAttachSocket), nil
}

// ExecAttachSocketPath is not implemented yet.
func (r *KrunmonOCIRuntime) ExecAttachSocketPath(_ *Container, _ string) (string, error) {
	return "", errKrunExec
}

// ExitFilePath is the path of the exit file of a container.
func (r *KrunmonOCIRuntime) ExitFilePath(ctr *Container) (string, error) {
	return r.conmon.ExitFilePath(ctr)
}

// OOMFilePath is the path of the oom file of a container.
func (r *KrunmonOCIRuntime) OOMFilePath(ctr *Container) (string, error) {
	return r.conmon.OOMFilePath(ctr)
}

// PersistDirectoryPath is the path of the persist directory of a container.
func (r *KrunmonOCIRuntime) PersistDirectoryPath(ctr *Container) (string, error) {
	return r.conmon.PersistDirectoryPath(ctr)
}

// RuntimeInfo provides information on the runtime.
func (r *KrunmonOCIRuntime) RuntimeInfo() (*define.ConmonInfo, *define.OCIRuntimeInfo, error) {
	return r.RuntimeVersionInfo()
}

// RuntimeVersionInfo provides version metadata.
func (r *KrunmonOCIRuntime) RuntimeVersionInfo() (*define.ConmonInfo, *define.OCIRuntimeInfo, error) {
	output, err := utils.ExecCmd(r.path, "--version")
	if err != nil {
		return nil, nil, fmt.Errorf("getting krunmon version: %w", err)
	}
	version := strings.TrimSpace(output)
	return &define.ConmonInfo{Path: r.path, Version: version},
		&define.OCIRuntimeInfo{Name: krunmonRuntimeName, Path: r.path, Version: version}, nil
}

// RuntimeFeatures returns nothing.
func (r *KrunmonOCIRuntime) RuntimeFeatures() string {
	return ""
}

// UpdateContainer is not implemented yet.
func (r *KrunmonOCIRuntime) UpdateContainer(_ *Container, _ *spec.LinuxResources) error {
	return errKrunNotImplemented("updating running containers")
}

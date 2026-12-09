//go:build linux

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	securejoin "github.com/cyphar/filepath-securejoin"
	"github.com/moby/sys/user"
	spec "github.com/opencontainers/runtime-spec/specs-go"
	"go.podman.io/podman/v6/pkg/krun"
	"golang.org/x/sys/unix"
)

// container is the container that the guest runs.
type container struct {
	procs  *processes
	pid    int
	exited <-chan syscall.WaitStatus
	output sync.WaitGroup // of the container, being sent to the host
	// windows are the credit of the output of the container.
	windows map[string]*window
	// console is the terminal of the container, if it has one.
	console *console
	// config and cfg are what the container runs with, once it runs.
	config *spec.Spec
	cfg    *krun.GuestConfig
}

// crunRuns numbers the runs of crun, for their logs.
var crunRuns atomic.Uint64

// start runs the container process.
func (c *container) start() error {
	var cfg krun.GuestConfig
	if err := readJSON(krun.GuestConfigFile, &cfg); err != nil {
		return err
	}
	var config spec.Spec
	if err := readJSON(krun.SpecFile, &config); err != nil {
		return err
	}
	if err := mountRootfs(&cfg); err != nil {
		return err
	}
	if err := configureNetwork(cfg.Interfaces); err != nil {
		return err
	}
	if err := adaptSpec(&config, &cfg); err != nil {
		return err
	}
	b, err := json.Marshal(&config)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(bundleDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), b, 0o600); err != nil {
		return err
	}
	c.config, c.cfg = &config, &cfg

	create := []string{"create", "--bundle", bundleDir, "--pid-file", pidFile, containerID}
	if config.Process.Terminal {
		if err := c.createWithTerminal(cfg.Stdin, create); err != nil {
			return err
		}
	} else {
		files, done, err := c.openStdio(cfg.Stdin)
		if err != nil {
			return err
		}
		err = c.crun(files, create...)
		done()
		if err != nil {
			return err
		}
	}
	c.pid, err = readPid(pidFile)
	if err != nil {
		return fmt.Errorf("reading the PID of the container: %w", err)
	}
	c.exited = c.procs.wait(c.pid)
	return c.crun(devNull(), "start", containerID)
}

// createWithTerminal creates the container with a terminal, which the host
// gets as standard output and, if stdin, standard input.
func (c *container) createWithTerminal(stdin bool, create []string) error {
	stdout, err := dial(krun.StreamStdout)
	if err != nil {
		return err
	}
	var in *os.File
	if stdin {
		if in, err = dial(krun.StreamStdin); err != nil {
			stdout.Close()
			return err
		}
	}
	master, err := c.createTerminal(filepath.Join(runDir, "console.sock"), create...)
	if err != nil {
		stdout.Close()
		if in != nil {
			in.Close()
		}
		return err
	}
	c.console.setMaster(master)
	relayTerminal(master, stdout, in, c.windows[krun.StreamStdout], &c.output)
	return nil
}

func readPid(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

var nullFile = sync.OnceValues(func() (*os.File, error) {
	return os.OpenFile(os.DevNull, os.O_RDWR, 0)
})

func devNull() [3]uintptr {
	f, err := nullFile()
	if err != nil {
		return [3]uintptr{0, 1, 2}
	}
	fd := f.Fd()
	return [3]uintptr{fd, fd, fd}
}

// crun runs a crun command, and returns the error that it logs.
func (c *container) crun(files [3]uintptr, args ...string) error {
	log := fmt.Sprintf("%s.%s.%d", crunLog, args[0], crunRuns.Add(1))
	defer os.Remove(log)
	argv := append([]string{crunPath, "--root", crunRoot, "--cgroup-manager", "cgroupfs", "--log", log, "--log-format", "json"}, args...)
	status, err := c.procs.run(argv, files)
	if err != nil {
		return fmt.Errorf("running crun: %w", err)
	}
	if status.Exited() && status.ExitStatus() == 0 {
		return nil
	}
	var msgs []string
	if f, err := os.Open(log); err == nil {
		defer f.Close()
		for dec := json.NewDecoder(f); ; {
			var entry struct {
				Msg   string `json:"msg"`
				Level string `json:"level"`
			}
			if dec.Decode(&entry) != nil {
				break
			}
			if entry.Level == "error" {
				msgs = append(msgs, entry.Msg)
			}
		}
	}
	if len(msgs) == 0 {
		msgs = []string{fmt.Sprintf("exit status %d", exitCode(status))}
	}
	return fmt.Errorf("crun: %s", strings.Join(msgs, ": "))
}

// openStdio connects pipes for the container with streams to the host. The
// returned function closes the ends of the container, once it has them.
func (c *container) openStdio(stdin bool) (files [3]uintptr, done func(), retErr error) {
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

	if stdin {
		stream, err := dial(krun.StreamStdin)
		if err != nil {
			return files, nil, err
		}
		r, w, err := os.Pipe()
		if err != nil {
			return files, nil, err
		}
		toClose = append(toClose, r)
		files[0] = r.Fd()
		go func() {
			_, _ = io.Copy(w, stream)
			w.Close()
			stream.Close()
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
		stream, err := dial(name)
		if err != nil {
			return files, nil, err
		}
		r, w, err := os.Pipe()
		if err != nil {
			return files, nil, err
		}
		toClose = append(toClose, w)
		files[i+1] = w.Fd()
		relayOutput(r, stream, c.windows[name], &c.output)
	}
	return files, done, nil
}

// wait waits for the container process and its output.
func (c *container) wait() krun.Event {
	status := <-c.exited
	// Usually the PID namespace ends with the process. If the container
	// shares the one of the guest, others may keep the output open.
	_ = os.WriteFile(filepath.Join("/sys/fs/cgroup", cgroupPath, "cgroup.kill"), []byte("1"), 0)
	c.output.Wait()
	return krun.Event{Event: krun.EventExited, Code: exitCode(status), OOM: oomKilled()}
}

func oomKilled() bool {
	b, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", cgroupPath, "memory.events"))
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(b)) {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] == "oom_kill" {
			return fields[1] != "0"
		}
	}
	return false
}

// unmount makes sure that the writable disk is complete and clean.
func (c *container) unmount() error {
	var errs []error
	for _, dir := range []string{rootfsDir, upperDir} {
		if err := unix.Unmount(dir, 0); err != nil {
			errs = append(errs, fmt.Errorf("unmounting %s: %w", dir, err))
		}
	}
	unix.Sync()
	return errors.Join(errs...)
}

// kill sends a signal to the container.
func (c *container) kill(signal int, all bool) error {
	if all {
		return c.crun(devNull(), "kill", "--all", containerID, strconv.Itoa(signal))
	}
	return unix.Kill(c.pid, unix.Signal(signal))
}

// adaptSpec changes the spec that libpod wrote on the host for the guest.
func adaptSpec(config *spec.Spec, cfg *krun.GuestConfig) error {
	if config.Process == nil || config.Linux == nil {
		return errors.New("the OCI runtime spec has no process or no linux section")
	}
	if config.Root == nil {
		config.Root = &spec.Root{}
	}
	config.Root.Path = rootfsDir
	config.Linux.CgroupsPath = cgroupPath
	// The guest only runs this container, so it is as private as a namespace.
	config.Linux.Namespaces = slices.DeleteFunc(config.Linux.Namespaces, func(ns spec.LinuxNamespace) bool {
		return ns.Type == spec.NetworkNamespace
	})

	for i, m := range config.Mounts {
		if m.Type != "bind" && !slices.Contains(m.Options, "bind") && !slices.Contains(m.Options, "rbind") {
			continue
		}
		source, ok := cfg.Mounts[m.Source]
		if !ok {
			return fmt.Errorf("mounting %s on %s: not shared with the guest", m.Source, m.Destination)
		}
		dst, err := mountSource(source, i)
		if err != nil {
			return fmt.Errorf("mounting %s on %s: %w", m.Source, m.Destination, err)
		}
		config.Mounts[i].Source = dst
	}
	execUser, err := resolveUser(config, cfg)
	if err != nil {
		return err
	}
	return prepareVolumes(config, cfg, execUser)
}

// mountSource returns where the source of the i-th mount of the spec is in the
// guest, mounting what it is on if needed.
func mountSource(source krun.Mount, i int) (string, error) {
	var dir string
	switch {
	case source.File != "":
		dst := filepath.Join(filesDir, strconv.Itoa(i))
		return dst, copyTree(filepath.Join(shareDir, source.File), dst)
	case source.Share != "":
		dir = filepath.Join(sharesDir, source.Share)
		if err := mountOnce(source.Share, dir, "virtiofs", ""); err != nil {
			return "", err
		}
	case source.Disk != "":
		devices, err := disks()
		if err != nil {
			return "", err
		}
		dev, ok := devices[source.Disk]
		if !ok {
			return "", fmt.Errorf("no disk %q", source.Disk)
		}
		dir = filepath.Join(disksDir, source.Disk)
		if err := mountOnce(dev, dir, "ext4", "discard"); err != nil {
			return "", err
		}
		// The root of an ext4 file system has a lost+found, which an
		// empty volume must not have.
		_ = os.Remove(filepath.Join(dir, "lost+found"))
	default:
		return "", errors.New("no source")
	}
	if source.Path == "" {
		return dir, nil
	}
	return securejoin.SecureJoin(dir, source.Path)
}

// mountOnce mounts a file system unless it is mounted already.
func mountOnce(source, target, fstype, data string) error {
	if _, err := os.Stat(target); err == nil {
		return nil
	}
	return mount(source, target, fstype, unix.MS_NOSUID|unix.MS_NODEV, data)
}

// prepareVolumes does for new volumes what libpod does on the host elsewhere:
// it copies what the image has where they are mounted, and gives them to the
// user of the container.
func prepareVolumes(config *spec.Spec, cfg *krun.GuestConfig, execUser *user.ExecUser) error {
	for _, vol := range cfg.Volumes {
		var dst string
		for _, m := range config.Mounts {
			if m.Destination == vol.Destination {
				dst = m.Source
			}
		}
		if dst == "" {
			continue
		}
		entries, err := os.ReadDir(dst)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			continue // not new
		}
		src, err := securejoin.SecureJoin(rootfsDir, vol.Destination)
		if err != nil {
			return err
		}
		st, err := os.Stat(src)
		switch {
		case err == nil && st.IsDir():
			if vol.CopyUp {
				if err := copyUp(src, dst); err != nil {
					return fmt.Errorf("copying %s to its volume: %w", vol.Destination, err)
				}
			}
			if !vol.Chown && !vol.CopyUp {
				continue
			}
			// As the directory of the image.
			if err := os.Chmod(dst, st.Mode().Perm()); err != nil {
				return err
			}
			sys := st.Sys().(*syscall.Stat_t)
			if err := os.Lchown(dst, int(sys.Uid), int(sys.Gid)); err != nil {
				return err
			}
		case vol.Chown:
			if err := os.Lchown(dst, execUser.Uid, execUser.Gid); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyUp copies a directory tree with its owners, modes and times.
func copyUp(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		switch {
		case d.IsDir():
			err = os.Mkdir(target, 0o700)
		case mode.IsRegular():
			err = copyFile(path, target)
		case mode&fs.ModeSymlink != 0:
			var link string
			if link, err = os.Readlink(path); err == nil {
				err = os.Symlink(link, target)
			}
		default:
			sys := info.Sys().(*syscall.Stat_t)
			err = unix.Mknod(target, sys.Mode, int(sys.Rdev))
		}
		if err != nil {
			return err
		}
		sys := info.Sys().(*syscall.Stat_t)
		if err := os.Lchown(target, int(sys.Uid), int(sys.Gid)); err != nil {
			return err
		}
		if mode&fs.ModeSymlink != 0 {
			return nil
		}
		if err := os.Chmod(target, mode&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)); err != nil {
			return err
		}
		return os.Chtimes(target, info.ModTime(), info.ModTime())
	})
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// resolveUser does what libpod does on the host where it can see the root
// filesystem: it looks up the user, and sets up what depends on it.
func resolveUser(config *spec.Spec, cfg *krun.GuestConfig) (*user.ExecUser, error) {
	paths, err := userFiles(config)
	if err != nil {
		return nil, err
	}
	execUser, err := user.GetExecUserPath(cfg.User, nil, paths["/etc/passwd"], paths["/etc/group"])
	if err != nil {
		return nil, fmt.Errorf("looking up user %q: %w", cfg.User, err)
	}
	groups, err := user.GetAdditionalGroupsPath(cfg.Groups, paths["/etc/group"])
	if err != nil {
		return nil, fmt.Errorf("looking up groups %v: %w", cfg.Groups, err)
	}

	u := &config.Process.User
	u.UID, u.GID = uint32(execUser.Uid), uint32(execUser.Gid)
	// The host cannot look users up, and the groups that it set are those
	// of a placeholder user: the guest sets them all.
	u.AdditionalGids = nil
	addGroup := func(gid int) {
		if !slices.Contains(u.AdditionalGids, uint32(gid)) {
			u.AdditionalGids = append(u.AdditionalGids, uint32(gid))
		}
	}
	if cfg.User != "" {
		addGroup(execUser.Gid)
	}
	for _, gid := range groups {
		addGroup(gid)
	}
	// An explicit group replaces those of the user.
	if !strings.Contains(cfg.User, ":") {
		for _, gid := range execUser.Sgids {
			addGroup(gid)
		}
	}

	if !slices.ContainsFunc(config.Process.Env, func(env string) bool { return strings.HasPrefix(env, "HOME=") }) {
		home := execUser.Home
		if home == "" {
			// As in the entry that addPasswdEntry adds.
			home = "/"
			if cfg.Passwd {
				home = config.Process.Cwd
			}
		}
		config.Process.Env = append(config.Process.Env, "HOME="+home)
	}
	if err := setupWorkDir(config, cfg, execUser); err != nil {
		return nil, err
	}
	if cfg.Passwd && !config.Root.Readonly {
		if err := addPasswdEntry(config, cfg, execUser, paths["/etc/passwd"]); err != nil {
			return nil, err
		}
	}
	return execUser, nil
}

// userFiles returns where /etc/passwd and /etc/group of the container are in
// the guest.
func userFiles(config *spec.Spec) (map[string]string, error) {
	paths := map[string]string{}
	for _, name := range []string{"/etc/passwd", "/etc/group"} {
		path, err := securejoin.SecureJoin(rootfsDir, name)
		if err != nil {
			return nil, err
		}
		for _, m := range config.Mounts {
			if m.Destination == name {
				path = m.Source
			}
		}
		paths[name] = path
	}
	return paths, nil
}

func setupWorkDir(config *spec.Spec, cfg *krun.GuestConfig, execUser *user.ExecUser) error {
	cwd := filepath.Clean(config.Process.Cwd)
	for _, m := range config.Mounts {
		if cwd == m.Destination || strings.HasPrefix(cwd, strings.TrimSuffix(m.Destination, "/")+"/") {
			return nil // in a mount
		}
	}
	dir, err := securejoin.SecureJoin(rootfsDir, cwd)
	if err != nil {
		return err
	}
	st, err := os.Stat(dir)
	switch {
	case err == nil:
		if !st.IsDir() {
			return fmt.Errorf("workdir %q exists in the container, but is not a directory", cwd)
		}
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return err
	case cfg.CreateWorkDir:
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		return os.Chown(dir, execUser.Uid, execUser.Gid)
	case dir != filepath.Join(rootfsDir, cwd):
		return nil // a symlink, maybe to a later mount: up to crun
	default:
		return fmt.Errorf("workdir %q does not exist on container", cwd)
	}
}

// addPasswdEntry adds an entry for a numeric user that has none.
func addPasswdEntry(config *spec.Spec, cfg *krun.GuestConfig, execUser *user.ExecUser, path string) error {
	name, _, _ := strings.Cut(cfg.User, ":")
	if _, err := strconv.ParseUint(name, 10, 32); err != nil {
		return nil
	}
	entries, err := user.ParsePasswdFileFilter(path, func(u user.User) bool { return u.Uid == execUser.Uid })
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(entries) > 0 {
		return nil
	}
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		return nil // no /etc
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "%d:*:%d:%d:container user:%s:/bin/sh\n", execUser.Uid, execUser.Uid, execUser.Gid, config.Process.Cwd)
	return err
}

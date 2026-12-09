// Package krun defines what the parts of the darwin engine agree on: libpod,
// krunmon (the helper that runs the microVM of a container) and krun-init (the
// init of the guest).
//
// krunmon is written in Rust and lives in another repository, so changes here
// must be made there too.
package krun

import spec "github.com/opencontainers/runtime-spec/specs-go"

const (
	// HostCID is the vsock address of the host.
	HostCID = 2
	// Port is the vsock port that krunmon listens on. The guest opens one
	// connection per Stream, and sends the name of the stream and a newline
	// on each before anything else.
	Port = 1024

	// ShareTag is the tag of the virtio-fs share with the files that libpod
	// prepares for the guest.
	ShareTag = "krun"

	// GuestConfigFile is the name of the GuestConfig in the share.
	GuestConfigFile = "guest.json"
	// SpecFile is the name of the OCI runtime spec in the share.
	SpecFile = "config.json"
)

// Names of the streams between the guest and krunmon.
const (
	// StreamControl carries a Request per line from krunmon, and an Event
	// per line from the guest.
	StreamControl = "control"
	StreamStdin   = "stdin"
	StreamStdout  = "stdout"
	StreamStderr  = "stderr"
)

// OutputWindow is how much output of a stream the guest may send that krunmon
// did not take yet. libkrun writes what the guest sends to the sockets of the
// host from the thread of the VM, and waits there while a socket is full, so
// a stream that krunmon stopped reading would stop all the others. krunmon
// always reads, and grants credit with OpCredit as it passes the output on.
// The output of the container starts with this credit, and the one of an exec
// session with none, until krunmon exec has the streams.
const OutputWindow = 1 << 20

// Names of the streams of an exec session. The guest opens them when krunmon
// asks it to run a command with OpExec, and sends the name of the stream, a
// space, the ID of the session and a newline before anything else. krunmon
// passes them on to the krunmon exec process of the session.
const (
	// StreamExecControl carries a Request per line from krunmon exec,
	// OpKill, OpResize or OpCredit, and an Event per line from the guest:
	// EventStarted or EventFailed, and then EventExited once the output
	// was sent.
	StreamExecControl = "exec-control"
	StreamExecStdin   = "exec-stdin"
	StreamExecStdout  = "exec-stdout"
	// StreamExecStderr is not there for a session with a terminal.
	StreamExecStderr = "exec-stderr"
)

// VMConfig describes a microVM. libpod writes it and krunmon reads it when the
// container starts.
type VMConfig struct {
	Kernel    string      `json:"kernel"`
	Initramfs string      `json:"initramfs"`
	CPUs      uint        `json:"cpus"`
	MemoryMiB uint64      `json:"memory_mib"`
	Disks     []Disk      `json:"disks"`
	Shares    []Share     `json:"shares"`
	Networks  []VMNetwork `json:"networks,omitempty"`
}

// Disk is a raw disk image, attached as a virtio-blk device.
type Disk struct {
	// ID is the serial number that the guest finds the disk by. It has at
	// most 20 characters.
	ID       string `json:"id"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"read_only"`
	// Lock is whether only one VM at a time may use the disk.
	Lock bool `json:"lock,omitempty"`
}

// Share is a directory of the host, attached as a virtio-fs device.
type Share struct {
	Tag      string `json:"tag"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"read_only"`
}

// GuestConfig is what the guest needs to know besides the OCI runtime spec.
type GuestConfig struct {
	// Layers are the IDs of the disks with the image layers, bottom first.
	Layers []string `json:"layers"`
	// Upper is the ID of the writable disk.
	Upper string `json:"upper"`
	// User is the user to run as, in the form that --user takes. Empty
	// means root.
	User string `json:"user,omitempty"`
	// Groups are the names or IDs of additional groups.
	Groups []string `json:"groups,omitempty"`
	// Passwd is whether to add an entry to /etc/passwd for a numeric user
	// that has none.
	Passwd bool `json:"passwd,omitempty"`
	// CreateWorkDir is whether to create the working directory if missing.
	CreateWorkDir bool `json:"create_workdir,omitempty"`
	// Mounts says where the guest finds the source of each bind mount of
	// the spec. The key is the source in the spec.
	Mounts map[string]Mount `json:"mounts,omitempty"`
	// Volumes are the named volumes that the guest prepares.
	Volumes []Volume `json:"volumes,omitempty"`
	// Stdin is whether the container reads standard input. If not, it gets
	// /dev/null.
	Stdin bool `json:"stdin,omitempty"`
	// Interfaces are the network interfaces to configure.
	Interfaces []Interface `json:"interfaces,omitempty"`
}

// Mount is the source of a bind mount, as the guest sees it. Exactly one of
// File, Share and Disk is set.
type Mount struct {
	// File is a path in the ShareTag share. The guest mounts a copy of it,
	// so that writes are possible but never reach the host.
	File string `json:"file,omitempty"`
	// Share is the tag of a virtio-fs share.
	Share string `json:"share,omitempty"`
	// Disk is the ID of a disk with an ext4 file system.
	Disk string `json:"disk,omitempty"`
	// Path is the relative path of the source in the share or disk.
	Path string `json:"path,omitempty"`
}

// Volume is a named volume that the guest prepares before the container
// starts, as libpod does on the host elsewhere.
type Volume struct {
	// Destination is that of the mount of the volume in the spec.
	Destination string `json:"destination"`
	// CopyUp is whether to copy what the image has at the destination into
	// the volume, if the volume is empty.
	CopyUp bool `json:"copy_up,omitempty"`
	// Chown is whether to give the volume to the user of the container, if
	// the volume is empty.
	Chown bool `json:"chown,omitempty"`
}

// Request is a message from krunmon to the guest.
type Request struct {
	Op string `json:"op"`
	// ID is returned in the reply.
	ID uint64 `json:"id,omitempty"`
	// Signal and All are for OpKill.
	Signal int  `json:"signal,omitempty"`
	All    bool `json:"all,omitempty"`
	// Height and Width are for OpResize.
	Height uint16 `json:"height,omitempty"`
	Width  uint16 `json:"width,omitempty"`
	// Session, Terminal, Stdin and Config are for OpExec. Session is the
	// ID of the exec session. Terminal is whether the command gets a
	// terminal, and Stdin whether it reads standard input from the host.
	Session  string      `json:"session,omitempty"`
	Terminal bool        `json:"terminal,omitempty"`
	Stdin    bool        `json:"stdin,omitempty"`
	Config   *ExecConfig `json:"config,omitempty"`
	// Stream and Bytes are for OpCredit. Stream is StreamStdout or
	// StreamStderr, of the container or of the exec session.
	Stream string `json:"stream,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
}

// Values of Request.Op.
const (
	// OpKill sends a signal to the container. The guest answers with an
	// EventReply.
	OpKill = "kill"
	// OpPowerOff tells the guest, after EventExited, that all output was
	// read and that it may power off.
	OpPowerOff = "poweroff"
	// OpResize sets the size of the terminal of the container or, on the
	// control stream of an exec session, of the session. There is no
	// reply.
	OpResize = "resize"
	// OpExec runs a command in the container. The guest opens the streams
	// of the session, and then answers with an EventReply.
	OpExec = "exec"
	// OpCredit grants credit for output: krunmon took Bytes more of the
	// stream. There is no reply.
	OpCredit = "credit"
)

// ExecConfig is a command to run in a running container. libpod writes it,
// and krunmon passes it on to the guest as it is, but for the initial size of
// the terminal, which it sets in Process.ConsoleSize.
type ExecConfig struct {
	// Process is the process to run. The guest sets its user, groups and
	// capabilities, which depend on the user, which only the guest can
	// look up.
	Process spec.Process `json:"process"`
	// User is the user to run as, in the form that --user takes. Empty
	// means root.
	User string `json:"user,omitempty"`
	// Privileged is whether the process gets all capabilities.
	Privileged bool `json:"privileged,omitempty"`
}

// Event is a message from the guest to krunmon.
type Event struct {
	Event string `json:"event"`
	// ID is the ID of the Request, for EventReply.
	ID uint64 `json:"id,omitempty"`
	// Error is the reason for EventFailed, or why the request of EventReply
	// failed. Empty means success.
	Error string `json:"error,omitempty"`
	// Code and OOM are for EventExited.
	Code int  `json:"code"`
	OOM  bool `json:"oom,omitempty"`
}

// Values of Event.Event.
const (
	// EventStarted means that the container process, or the command of an
	// exec session, runs.
	EventStarted = "started"
	// EventFailed means that the container, or the command of an exec
	// session, could not be started.
	EventFailed = "failed"
	// EventExited means that the container process exited, and that its
	// file systems are unmounted, or that the command of an exec session
	// exited. All output was sent before.
	EventExited = "exited"
	// EventReply answers a Request.
	EventReply = "reply"
)

// NetworkAttachRequest asks krun-net, the switch of a network, to attach a VM.
// It is one line of JSON on its socket. krun-net answers with a
// NetworkAttachReply and, on success, passes one end of a datagram socket pair
// for the virtio-net device of the VM. The VM is on the network until the
// connection is closed.
type NetworkAttachRequest struct {
	// Op is NetworkOpAttach or NetworkOpPing.
	Op string `json:"op"`
	// IP is the address of the VM.
	IP string `json:"ip,omitempty"`
	// Names resolve to IP on the network.
	Names []string `json:"names,omitempty"`
	// Ports are published on the host.
	Ports []NetworkPort `json:"ports,omitempty"`
}

// NetworkPort is a port published on the host.
type NetworkPort struct {
	HostIP        string `json:"host_ip"`
	HostPort      uint16 `json:"host_port"`
	ContainerPort uint16 `json:"container_port"`
	// Protocol is tcp or udp.
	Protocol string `json:"protocol"`
	// Range is the number of ports, from HostPort and ContainerPort on.
	Range uint16 `json:"range"`
}

// NetworkAttachReply is the reply of krun-net.
type NetworkAttachReply struct {
	Error string `json:"error,omitempty"`
}

// Values of NetworkAttachRequest.Op.
const (
	NetworkOpAttach = "attach"
	// NetworkOpPing checks that krun-net runs.
	NetworkOpPing = "ping"
)

// Interface is a network interface of the guest.
type Interface struct {
	// MAC finds the interface in the guest.
	MAC string `json:"mac"`
	// Name is the name to give it.
	Name string `json:"name"`
	// Addresses are in CIDR notation.
	Addresses []string `json:"addresses"`
	Gateway   string   `json:"gateway,omitempty"`
	MTU       int      `json:"mtu,omitempty"`
}

// VMNetwork attaches a VM to the switch of a network.
type VMNetwork struct {
	// Socket is that of krun-net.
	Socket  string               `json:"socket"`
	MAC     string               `json:"mac"`
	Request NetworkAttachRequest `json:"request"`
}

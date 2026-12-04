// Package krun defines what the parts of the darwin engine agree on: libpod,
// krunmon (the helper that runs the microVM of a container) and krun-init (the
// init of the guest).
//
// krunmon is written in Rust and lives in another repository, so changes here
// must be made there too.
package krun

const (
	// HostCID is the vsock address of the host.
	HostCID = 2
	// Port is the vsock port that krunmon listens on. The guest opens one
	// connection per Stream, and sends the name of the stream and a newline
	// on each before anything else.
	Port = 1024

	// ShareTag is the tag of the virtio-fs share with the files in
	// GuestDir.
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

// VMConfig describes a microVM. libpod writes it and krunmon reads it when the
// container starts.
type VMConfig struct {
	Kernel    string  `json:"kernel"`
	Initramfs string  `json:"initramfs"`
	CPUs      uint    `json:"cpus"`
	MemoryMiB uint64  `json:"memory_mib"`
	Disks     []Disk  `json:"disks"`
	Shares    []Share `json:"shares"`
}

// Disk is a raw disk image, attached as a virtio-blk device.
type Disk struct {
	// ID is the serial number that the guest finds the disk by. It has at
	// most 20 characters.
	ID       string `json:"id"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"read_only"`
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
	// Files maps the sources of bind mounts in the spec to paths in the
	// share. The guest mounts a copy, so that writes are possible but never
	// reach the host.
	Files map[string]string `json:"files,omitempty"`
	// Stdin is whether the container reads standard input. If not, it gets
	// /dev/null.
	Stdin bool `json:"stdin,omitempty"`
}

// Request is a message from krunmon to the guest.
type Request struct {
	Op string `json:"op"`
	// ID is returned in the reply.
	ID uint64 `json:"id,omitempty"`
	// Signal and All are for OpKill.
	Signal int  `json:"signal,omitempty"`
	All    bool `json:"all,omitempty"`
}

// Values of Request.Op.
const (
	// OpKill sends a signal to the container. The guest answers with an
	// EventReply.
	OpKill = "kill"
	// OpPowerOff tells the guest, after EventExited, that all output was
	// read and that it may power off.
	OpPowerOff = "poweroff"
)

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
	// EventStarted means that the container process runs.
	EventStarted = "started"
	// EventFailed means that the container could not be started.
	EventFailed = "failed"
	// EventExited means that the container process exited, and that its
	// file systems are unmounted. All output was sent before.
	EventExited = "exited"
	// EventReply answers a Request.
	EventReply = "reply"
)

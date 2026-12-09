//go:build darwin

// krun-net is the network of the darwin engine: a user-space switch with NAT,
// DNS and port forwarding (gvisor-tap-vsock) for the microVMs of one Podman
// network. libpod starts one per network when a container needs it, and it
// exits once no VM used it for a while.
//
// krunmon connects to its socket for each VM, sends an AttachRequest, and gets
// back one end of a datagram socket pair for libkrun's virtio-net device. The
// VM stays on the network, with its DNS names and published ports, as long as
// krunmon keeps that connection open.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/containers/gvisor-tap-vsock/pkg/types"
	"github.com/containers/gvisor-tap-vsock/pkg/virtualnetwork"
	"github.com/sirupsen/logrus"
	"go.podman.io/podman/v6/pkg/krun"
	"golang.org/x/sys/unix"
)

const (
	// zone is where container names are, as with aardvark-dns.
	zone = "dns.podman."
	// placeholder keeps the zone valid when no container is attached.
	placeholder = "krun-net-placeholder"
	// bufferSize is that of both ends of a socket pair. On macOS the send
	// buffer of a datagram socket limits the size of a datagram.
	bufferSize = 1 << 20
)

func main() {
	var (
		socket  = flag.String("socket", "", "path of the socket for krunmon")
		subnet  = flag.String("subnet", "", "subnet of the network")
		gateway = flag.String("gateway", "", "address of the gateway, which also serves DNS")
		mtu     = flag.Int("mtu", 1500, "MTU of the network")
		idle    = flag.Duration("idle", 30*time.Second, "exit after so long without VMs")
		debug   = flag.Bool("debug", false, "log debug messages")
	)
	flag.Parse()
	if *debug {
		logrus.SetLevel(logrus.DebugLevel)
	}
	if err := run(*socket, *subnet, *gateway, *mtu, *idle); err != nil {
		logrus.Errorf("krun-net: %v", err)
		os.Exit(1)
	}
}

func run(socket, subnet, gateway string, mtu int, idle time.Duration) error {
	if socket == "" || subnet == "" || gateway == "" {
		return errors.New("--socket, --subnet and --gateway are required")
	}
	// Only one switch per network: the others exit.
	lock, err := os.OpenFile(socket+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		logrus.Debugf("Another switch runs for %s: %v", socket, err)
		return nil // that one serves the network
	}

	vn, err := virtualnetwork.New(&types.Configuration{
		MTU:               mtu,
		Subnet:            subnet,
		GatewayIP:         gateway,
		GatewayMacAddress: "5a:94:ef:e4:0c:dd",
		DNS:               []types.Zone{{Name: zone, Records: []types.Record{{Name: placeholder, IP: net.ParseIP(gateway)}}}},
		Protocol:          types.VfkitProtocol,
	})
	if err != nil {
		return err
	}

	// The path of a socket is short on darwin: bind it relative to its
	// directory. The process has no other use of the working directory.
	if err := os.Chdir(filepath.Dir(socket)); err != nil {
		return err
	}
	name := filepath.Base(socket)
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: name, Net: "unix"})
	if err != nil {
		return err
	}
	ln.SetUnlinkOnClose(true)

	s := &switchServer{vn: vn, gateway: net.ParseIP(gateway), records: map[*attachment]bool{}, wakeup: make(chan struct{}, 1)}
	go s.exitWhenIdle(ln, idle)
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go s.serve(conn)
	}
}

type switchServer struct {
	vn      *virtualnetwork.VirtualNetwork
	gateway net.IP

	mu sync.Mutex
	// records are the attached VMs.
	records map[*attachment]bool
	// lastSeen is when the last VM left.
	lastSeen time.Time
	wakeup   chan struct{}
}

type attachment struct {
	krun.NetworkAttachRequest
	ip      net.IP
	conn    net.Conn
	exposed []types.ExposeRequest
}

// exitWhenIdle closes the listener once no VM was attached for a while.
func (s *switchServer) exitWhenIdle(ln *net.UnixListener, idle time.Duration) {
	s.mu.Lock()
	s.lastSeen = time.Now()
	s.mu.Unlock()
	for {
		select {
		case <-time.After(time.Second):
		case <-s.wakeup:
		}
		s.mu.Lock()
		done := len(s.records) == 0 && time.Since(s.lastSeen) > idle
		s.mu.Unlock()
		if done {
			ln.Close()
			return
		}
	}
}

func (s *switchServer) serve(conn *net.UnixConn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	line, err := r.ReadBytes('\n')
	if err != nil {
		return
	}
	var req krun.NetworkAttachRequest
	if err := json.Unmarshal(line, &req); err != nil {
		reply(conn, fmt.Errorf("invalid request: %w", err), -1)
		return
	}
	if req.Op == krun.NetworkOpPing {
		reply(conn, nil, -1)
		return
	}
	a := &attachment{NetworkAttachRequest: req, ip: net.ParseIP(req.IP)}
	vmEnd, err := s.attach(a)
	if err != nil {
		reply(conn, err, -1)
		return
	}
	defer s.detach(a)
	// Not closed before krunmon has it: macOS may flush a socket whose
	// descriptor is in flight while nothing else refers to it, as its
	// collector of descriptors that nothing can receive runs whenever a
	// Unix socket closes, and can see one that is being received as such.
	defer unix.Close(vmEnd)
	reply(conn, nil, vmEnd)
	// The VM is on the network until krunmon closes the connection.
	_, _ = r.ReadByte()
}

func reply(conn *net.UnixConn, err error, fd int) {
	var msg krun.NetworkAttachReply
	if err != nil {
		msg.Error = err.Error()
	}
	b, err := json.Marshal(msg)
	if err != nil {
		logrus.Errorf("Replying: %v", err)
		return
	}
	var oob []byte
	if fd >= 0 {
		oob = unix.UnixRights(fd)
	}
	if _, _, err := conn.WriteMsgUnix(append(b, '\n'), oob, nil); err != nil {
		logrus.Debugf("Replying: %v", err)
	}
}

// attach connects a VM to the switch and returns the end of its socket pair.
func (s *switchServer) attach(a *attachment) (_ int, retErr error) {
	if a.ip == nil {
		return -1, fmt.Errorf("invalid address %q", a.IP)
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		return -1, err
	}
	for _, fd := range fds {
		unix.CloseOnExec(fd)
		for _, opt := range []int{unix.SO_SNDBUF, unix.SO_RCVBUF} {
			if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, opt, bufferSize); err != nil {
				unix.Close(fds[0])
				unix.Close(fds[1])
				return -1, err
			}
		}
	}
	file := os.NewFile(uintptr(fds[0]), "switch")
	c, err := net.FileConn(file)
	file.Close()
	if err != nil {
		unix.Close(fds[1])
		return -1, err
	}
	defer func() {
		if retErr != nil {
			c.Close()
			unix.Close(fds[1])
		}
	}()

	var exposed []types.ExposeRequest
	defer func() {
		if retErr != nil {
			for _, e := range exposed {
				_ = s.call("/services/forwarder/unexpose", types.UnexposeRequest{Local: e.Local, Protocol: e.Protocol})
			}
		}
	}()
	for _, p := range a.Ports {
		for i := range max(p.Range, 1) {
			e := types.ExposeRequest{
				Local:    net.JoinHostPort(p.HostIP, strconv.Itoa(int(p.HostPort+i))),
				Remote:   net.JoinHostPort(a.IP, strconv.Itoa(int(p.ContainerPort+i))),
				Protocol: types.TransportProtocol(p.Protocol),
			}
			if err := s.call("/services/forwarder/expose", e); err != nil {
				return -1, fmt.Errorf("publishing port %s/%s: %w", e.Local, e.Protocol, err)
			}
			exposed = append(exposed, e)
		}
	}
	a.exposed = exposed

	s.mu.Lock()
	s.records[a] = true
	err = s.updateZone()
	s.mu.Unlock()
	if err != nil {
		return -1, err
	}

	go func() {
		// Until the VM closes its end.
		if err := s.vn.AcceptVfkit(context.Background(), pairConn{c}); err != nil {
			logrus.Debugf("VM %s left: %v", a.IP, err)
		}
	}()
	a.conn = c
	return fds[1], nil
}

func (s *switchServer) detach(a *attachment) {
	a.conn.Close()
	for _, e := range a.exposed {
		if err := s.call("/services/forwarder/unexpose", types.UnexposeRequest{Local: e.Local, Protocol: e.Protocol}); err != nil {
			logrus.Errorf("Unpublishing port %s: %v", e.Local, err)
		}
	}
	s.mu.Lock()
	delete(s.records, a)
	if err := s.updateZone(); err != nil {
		logrus.Errorf("Updating DNS: %v", err)
	}
	s.lastSeen = time.Now()
	s.mu.Unlock()
	select {
	case s.wakeup <- struct{}{}:
	default:
	}
}

// updateZone sets the DNS records of the attached VMs.
func (s *switchServer) updateZone() error {
	records := []types.Record{{Name: placeholder, IP: s.gateway}}
	for a := range s.records {
		for _, name := range a.Names {
			if !slices.ContainsFunc(records, func(r types.Record) bool { return r.Name == name }) {
				records = append(records, types.Record{Name: name, IP: a.ip})
			}
		}
	}
	return s.call("/services/dns/add", types.Zone{Name: zone, Records: records})
}

// call calls the HTTP API of the switch, in this process.
func (s *switchServer) call(path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	rec := httptest.NewRecorder()
	s.vn.ServicesMux().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b)))
	if rec.Code != http.StatusOK {
		return errors.New(string(bytes.TrimSpace(rec.Body.Bytes())))
	}
	return nil
}

// pairConn is a socket pair, which has no addresses that the switch could log.
type pairConn struct {
	net.Conn
}

func (pairConn) LocalAddr() net.Addr  { return &net.UnixAddr{Name: "switch", Net: "unixgram"} }
func (pairConn) RemoteAddr() net.Addr { return &net.UnixAddr{Name: "vm", Net: "unixgram"} }

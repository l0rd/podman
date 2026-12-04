//go:build !remote

package libpod

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
	"go.podman.io/common/libnetwork/types"
	"go.podman.io/podman/v6/pkg/krun"
)

const (
	// krunNetBinary is the switch of a network.
	krunNetBinary = "krun-net"
	// krunNetStartTimeout is how long a switch may take to start.
	krunNetStartTimeout = 5 * time.Second
)

// networks returns the network interfaces of a container, and how krunmon
// attaches its VM to the switch of each network, which it starts if needed.
func (r *KrunmonOCIRuntime) networks(ctr *Container) ([]krun.Interface, []krun.VMNetwork, error) {
	if len(ctr.state.NetworkStatus) == 0 {
		return nil, nil, nil
	}
	networks, err := ctr.networks()
	if err != nil {
		return nil, nil, err
	}
	opts := ctr.getNetworkOptions(networks)
	// Ports are published on the first network that is not internal, as
	// with netavark.
	portsDone := false

	var interfaces []krun.Interface
	var vmNetworks []krun.VMNetwork
	for _, netOpts := range opts.Networks {
		status, ok := ctr.state.NetworkStatus[netOpts.Name]
		if !ok {
			continue
		}
		network, err := ctr.runtime.network.NetworkInspect(netOpts.Name)
		if err != nil {
			return nil, nil, err
		}
		if len(network.Subnets) == 0 {
			return nil, nil, fmt.Errorf("network %s has no subnet", network.Name)
		}
		mtu := 0
		if v, ok := network.Options[types.MTUOption]; ok {
			if mtu, err = strconv.Atoi(v); err != nil {
				return nil, nil, fmt.Errorf("MTU of network %s: %w", network.Name, err)
			}
		}
		socket, err := r.startSwitch(ctr, &network, mtu)
		if err != nil {
			return nil, nil, err
		}
		for name, iface := range status.Interfaces {
			guestIface := krun.Interface{MAC: iface.MacAddress.String(), Name: name, MTU: mtu}
			req := krun.NetworkAttachRequest{Op: krun.NetworkOpAttach}
			for _, addr := range iface.Subnets {
				guestIface.Addresses = append(guestIface.Addresses, addr.IPNet.String())
				if addr.Gateway != nil && guestIface.Gateway == "" && !network.Internal {
					guestIface.Gateway = addr.Gateway.String()
				}
				if addr.IPNet.IP.To4() != nil && req.IP == "" {
					req.IP = addr.IPNet.IP.String()
				}
			}
			if network.DNSEnabled {
				req.Names = ctr.dnsNamesForNetwork(netOpts.Aliases)
			}
			if !portsDone && !network.Internal {
				portsDone = true
				for _, p := range opts.PortMappings {
					for _, proto := range []string{"tcp", "udp"} {
						if slices.Contains(splitProtocols(p.Protocol), proto) {
							req.Ports = append(req.Ports, krun.NetworkPort{
								HostIP: p.HostIP, HostPort: p.HostPort, ContainerPort: p.ContainerPort,
								Protocol: proto, Range: p.Range,
							})
						}
					}
				}
			}
			interfaces = append(interfaces, guestIface)
			vmNetworks = append(vmNetworks, krun.VMNetwork{Socket: socket, MAC: guestIface.MAC, Request: req})
		}
	}
	// Only the first interface with a gateway gets the default route.
	gateway := false
	for i := range interfaces {
		if interfaces[i].Gateway != "" {
			if gateway {
				interfaces[i].Gateway = ""
			}
			gateway = true
		}
	}
	return interfaces, vmNetworks, nil
}

func splitProtocols(s string) []string {
	var res []string
	for p := range strings.SplitSeq(s, ",") {
		res = append(res, strings.TrimSpace(p))
	}
	return res
}

// startSwitch starts the switch of a network unless it runs, and returns the
// path of its socket.
func (r *KrunmonOCIRuntime) startSwitch(ctr *Container, network *types.Network, mtu int) (string, error) {
	// The name of a network may be long, and the path of a socket may not.
	sum := sha256.Sum256([]byte(network.ID))
	dir := filepath.Join(ctr.runtime.storageConfig.RunRoot, "networks", krunNetBinary)
	socket := filepath.Join(dir, hex.EncodeToString(sum[:])[:16]+".sock")
	if pingSwitch(socket) == nil {
		return socket, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	binary, err := r.config.FindHelperBinary(krunNetBinary, false)
	if err != nil {
		return "", err
	}
	subnet := network.Subnets[0]
	if subnet.Gateway == nil {
		return "", fmt.Errorf("network %s has no gateway", network.Name)
	}
	args := []string{"--socket", socket, "--subnet", subnet.Subnet.String(), "--gateway", subnet.Gateway.String()}
	if mtu > 0 {
		args = append(args, "--mtu", strconv.Itoa(mtu))
	}
	log, err := os.OpenFile(filepath.Join(dir, network.ID[:16]+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return "", err
	}
	defer log.Close()
	cmd := exec.Command(binary, args...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("starting the switch of network %s: %w", network.Name, err)
	}
	logrus.Debugf("Started the switch of network %s: PID %d", network.Name, cmd.Process.Pid)
	// It goes on in the background; another may have won.
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.Now().Add(krunNetStartTimeout)
	for {
		err := pingSwitch(socket)
		if err == nil {
			return socket, nil
		}
		select {
		case err := <-exited:
			logrus.Debugf("The switch of network %s exited: %v", network.Name, err)
			if pingSwitch(socket) == nil {
				return socket, nil
			}
			exited = nil
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("the switch of network %s did not start, see %s: %w", network.Name, log.Name(), err)
		}
	}
}

// pingSwitch checks that the switch with the given socket runs.
func pingSwitch(socket string) error {
	conn, err := openUnixSocket(socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	b, _ := json.Marshal(krun.NetworkAttachRequest{Op: krun.NetworkOpPing})
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return err
	}
	var reply krun.NetworkAttachReply
	if err := json.Unmarshal(line, &reply); err != nil {
		return err
	}
	if reply.Error != "" {
		return errors.New(reply.Error)
	}
	return nil
}

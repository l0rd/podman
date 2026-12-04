//go:build linux

package main

import (
	"fmt"
	"net"
	"strings"

	"github.com/vishvananda/netlink"
	"go.podman.io/podman/v6/pkg/krun"
)

// configureNetwork sets up the network interfaces of the guest as libpod
// allocated them. They are found by their MAC addresses.
func configureNetwork(interfaces []krun.Interface) error {
	links, err := netlink.LinkList()
	if err != nil {
		return err
	}
	for _, iface := range interfaces {
		var link netlink.Link
		for _, l := range links {
			if strings.EqualFold(l.Attrs().HardwareAddr.String(), iface.MAC) {
				link = l
			}
		}
		if link == nil {
			return fmt.Errorf("no network interface with MAC address %s", iface.MAC)
		}
		if err := configureInterface(link, &iface); err != nil {
			return fmt.Errorf("configuring %s: %w", iface.Name, err)
		}
	}
	return nil
}

func configureInterface(link netlink.Link, iface *krun.Interface) error {
	if iface.Name != "" && link.Attrs().Name != iface.Name {
		if err := netlink.LinkSetName(link, iface.Name); err != nil {
			return err
		}
	}
	if iface.MTU > 0 {
		if err := netlink.LinkSetMTU(link, iface.MTU); err != nil {
			return err
		}
	}
	for _, cidr := range iface.Addresses {
		addr, err := netlink.ParseAddr(cidr)
		if err != nil {
			return err
		}
		if err := netlink.AddrAdd(link, addr); err != nil {
			return fmt.Errorf("adding %s: %w", cidr, err)
		}
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return err
	}
	if iface.Gateway == "" {
		return nil
	}
	gw := net.ParseIP(iface.Gateway)
	if gw == nil {
		return fmt.Errorf("invalid gateway %q", iface.Gateway)
	}
	return netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: gw})
}

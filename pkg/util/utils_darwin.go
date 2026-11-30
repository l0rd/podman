//go:build darwin

package util

import (
	"errors"
	"fmt"

	spec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/runtime-tools/generate"
)

func GetContainerPidInformationDescriptors() ([]string, error) {
	return []string{}, errors.New("this function is not supported on darwin")
}

// AddPrivilegedDevices is a no-op on darwin: containers run in a Linux
// microVM and the guest exposes its own devices.
func AddPrivilegedDevices(_ *generate.Generator, _ bool) error {
	return nil
}

// DeviceFromPath is not supported on darwin: host devices cannot be passed
// to a container running in a Linux microVM.
func DeviceFromPath(path string) (*spec.LinuxDevice, error) {
	return nil, fmt.Errorf("adding host device %s: not supported on darwin", path)
}

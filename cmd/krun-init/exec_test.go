//go:build linux

package main

import (
	"io"
	"os"
	"sync"
	"testing"
	"time"

	spec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/common/pkg/capabilities"
)

func TestWindow(t *testing.T) {
	w := newWindow(5)
	assert.Equal(t, 3, w.take(3))
	assert.Equal(t, 2, w.take(10))

	took := make(chan int)
	go func() { took <- w.take(4) }()
	select {
	case n := <-took:
		t.Fatalf("took %d bytes without credit", n)
	case <-time.After(50 * time.Millisecond):
	}
	w.grant(0)
	w.grant(-1)
	w.grant(3)
	assert.Equal(t, 3, <-took)

	go func() { took <- w.take(1) }()
	w.close()
	assert.Equal(t, 0, <-took)
	assert.Equal(t, 0, w.take(1))
}

func TestRelaySendsWithinCredit(t *testing.T) {
	src, in, err := os.Pipe()
	require.NoError(t, err)
	out, dst, err := os.Pipe()
	require.NoError(t, err)
	defer out.Close()

	w := newWindow(3)
	var wg sync.WaitGroup
	relayOutput(src, dst, w, &wg)
	_, err = in.WriteString("hello")
	require.NoError(t, err)

	buf := make([]byte, 16)
	n, err := out.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "hel", string(buf[:n]))

	w.grant(2)
	require.NoError(t, in.Close())
	rest, err := io.ReadAll(out)
	require.NoError(t, err)
	assert.Equal(t, "lo", string(rest))
	wg.Wait()
}

func TestExecCapabilities(t *testing.T) {
	ctr := &spec.LinuxCapabilities{
		Bounding:  []string{"CAP_CHOWN", "CAP_KILL", "CAP_NET_RAW"},
		Effective: []string{"CAP_CHOWN"},
		Permitted: []string{"CAP_CHOWN"},
	}
	process := func() *spec.Process {
		return &spec.Process{Capabilities: &spec.LinuxCapabilities{
			Bounding:    ctr.Bounding,
			Effective:   ctr.Effective,
			Inheritable: []string{"CAP_KILL"},
			Permitted:   ctr.Permitted,
		}}
	}

	p := process()
	require.NoError(t, execCapabilities(p, ctr, false, true, false))
	assert.Equal(t, ctr.Bounding, p.Capabilities.Effective, "root")
	assert.Equal(t, ctr.Bounding, p.Capabilities.Permitted, "root")
	assert.Empty(t, p.Capabilities.Inheritable, "root")
	assert.Empty(t, p.Capabilities.Ambient, "root")

	p = process()
	require.NoError(t, execCapabilities(p, ctr, false, false, true))
	for _, set := range [][]string{p.Capabilities.Effective, p.Capabilities.Permitted, p.Capabilities.Inheritable, p.Capabilities.Ambient} {
		assert.Equal(t, ctr.Effective, set, "the user of the container")
	}

	p = process()
	require.NoError(t, execCapabilities(p, ctr, false, false, false))
	assert.Equal(t, ctr.Effective, p.Capabilities.Effective, "another user")
	assert.Empty(t, p.Capabilities.Inheritable, "another user")

	p = process()
	require.NoError(t, execCapabilities(p, ctr, true, true, false))
	all, err := capabilities.BoundingSet()
	require.NoError(t, err)
	assert.Equal(t, all, p.Capabilities.Bounding, "privileged")
	assert.Equal(t, all, p.Capabilities.Effective, "privileged")

	p = &spec.Process{}
	require.NoError(t, execCapabilities(p, nil, false, true, false))
	assert.Empty(t, p.Capabilities.Effective, "a container without capabilities")
}

func TestValidID(t *testing.T) {
	assert.True(t, validID("0a1B2c"))
	for _, id := range []string{"", "../x", "a b", "a/b", "a\n"} {
		assert.False(t, validID(id), "%q", id)
	}
}

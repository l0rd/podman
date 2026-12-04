//go:build !remote

package libpod

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
)

func openUnixSocket(path string) (*net.UnixConn, error) {
	// socket paths can be too long to fit into a sockaddr_un so we create a shorter symlink.
	tmpdir, err := os.MkdirTemp("", "podman")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpdir)
	tmpsockpath := filepath.Join(tmpdir, "sock")
	if err := os.Symlink(path, tmpsockpath); err != nil {
		return nil, err
	}
	return net.DialUnix("unix", nil, &net.UnixAddr{Name: tmpsockpath, Net: "unix"})
}

// attachReader returns a reader that returns one message of the attach socket
// per call. There are no packet sockets on darwin, so krunmon sends the length
// of each message first.
func attachReader(conn *net.UnixConn) io.Reader {
	return &packetReader{bufio.NewReader(conn)}
}

type packetReader struct {
	r *bufio.Reader
}

func (p *packetReader) Read(buf []byte) (int, error) {
	var header [4]byte
	if _, err := io.ReadFull(p.r, header[:]); err != nil {
		return 0, err
	}
	size := binary.BigEndian.Uint32(header[:])
	if uint64(size) > uint64(len(buf)) {
		return 0, fmt.Errorf("message of %d bytes on the attach socket is too long", size)
	}
	return io.ReadFull(p.r, buf[:size])
}

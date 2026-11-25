//go:build darwin && arm64 && cgo

package hub

import (
	"net"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

var nativeAgentQuotaSocket = makeAgentQuotaSocket

func makeAgentQuotaSocket() (net.Conn, *os.File, error) {
	// Darwin has no SOCK_CLOEXEC for socketpair. Protect the two descriptors
	// against concurrent exec until both have close-on-exec set.
	syscall.ForkLock.Lock()
	fd, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err == nil {
		unix.CloseOnExec(fd[0])
		unix.CloseOnExec(fd[1])
	}
	syscall.ForkLock.Unlock()
	if err != nil {
		return nil, nil, err
	}
	parent := os.NewFile(uintptr(fd[0]), "host-quota-control")
	defer parent.Close()
	child := os.NewFile(uintptr(fd[1]), "runner-quota-control")
	conn, err := net.FileConn(parent)
	if err != nil {
		_ = child.Close()
		return nil, nil, err
	}
	return conn, child, nil
}

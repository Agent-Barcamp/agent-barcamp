package agent

import "syscall"

// solLocal and localPeerPID are SOL_LOCAL and LOCAL_PEERPID of
// <sys/un.h>, which package syscall does not name.
const (
	solLocal     = 0
	localPeerPID = 0x002
)

// peerPID returns the process at the other end of a Unix socket.
func peerPID(fd int) (int, error) {
	return syscall.GetsockoptInt(fd, solLocal, localPeerPID)
}

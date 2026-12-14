//go:build !linux && !darwin

package agent

import "errors"

// peerPID is not known on this OS, so an older helper without the
// shutdown route is never signalled here.
func peerPID(int) (int, error) {
	return 0, errors.New("the process behind a Unix socket is unknown on this system")
}

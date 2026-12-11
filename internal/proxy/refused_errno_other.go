//go:build !windows

package proxy

import "syscall"

// isConnRefusedErrno reports whether errno is a connection-refused errno.
// On unix-likes the dial error chain carries ECONNREFUSED directly.
func isConnRefusedErrno(errno syscall.Errno) bool {
	return errno == syscall.ECONNREFUSED
}

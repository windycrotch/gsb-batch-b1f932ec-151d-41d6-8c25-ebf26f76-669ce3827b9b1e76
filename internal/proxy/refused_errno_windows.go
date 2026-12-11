//go:build windows

package proxy

import "syscall"

// wsaConnRefused is the Winsock error a refused connect actually returns on
// Windows (WSAECONNREFUSED, 10061). The syscall package does not export the
// WSA* constants, so the value is spelled out here.
const wsaConnRefused = syscall.Errno(10061)

// isConnRefusedErrno reports whether errno is a connection-refused errno.
// Windows dials fail with WSAECONNREFUSED (10061); the POSIX-named
// syscall.ECONNREFUSED also exists on Windows with a different value, so
// both are accepted — the latter keeps synthetic errors (and any stdlib
// path that maps WSA errnos to POSIX ones) classified correctly.
func isConnRefusedErrno(errno syscall.Errno) bool {
	return errno == wsaConnRefused || errno == syscall.ECONNREFUSED
}

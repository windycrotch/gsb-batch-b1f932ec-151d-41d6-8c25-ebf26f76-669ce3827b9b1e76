//go:build windows

package netx

// tuneSocket is a no-op on Windows: x/sys/unix socket options are not
// available, and the Windows gnet build is a development-only target.
func tuneSocket(fd int) (err error) {
	return nil
}

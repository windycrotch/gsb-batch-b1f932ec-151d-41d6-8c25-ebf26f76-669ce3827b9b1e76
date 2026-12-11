package api

import (
	"errors"
	"strings"
	"syscall"
)

// isSymlinkPrivilegeError reports whether os.Symlink failed because the host
// does not grant SeCreateSymbolicLinkPrivilege (Windows without Developer
// Mode). Linux/macOS CI and Windows hosts with Developer Mode never hit it.
// Tests that need a real symlink use this to skip just the symlink-specific
// assertion instead of failing the whole package on a locked-down Windows box.
func isSymlinkPrivilegeError(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) && errno == 1314 { // ERROR_PRIVILEGE_NOT_HELD
		return true
	}
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "privilege")
}

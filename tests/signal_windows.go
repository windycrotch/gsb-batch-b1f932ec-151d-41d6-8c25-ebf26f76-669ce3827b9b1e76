//go:build windows

package tests

import (
	"os/exec"
	"syscall"
)

// configureProcessGroup starts the child in a new process group, which is what
// makes it the target of a console control event.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
	}
}

// sendTermination asks the child to shut down.
//
// A Windows console has no SIGTERM. The equivalent request is CTRL_BREAK_EVENT,
// delivered to the child's process group, which the Go runtime surfaces as
// os.Interrupt and the service handles as a shutdown request. TerminateProcess -
// what `kill -TERM` from Git Bash uses - cannot be trapped by any process, so it
// is deliberately not used here: it would prove nothing about the shutdown path.
func sendTermination(cmd *exec.Cmd) error {
	kernel32, err := syscall.LoadDLL("kernel32.dll")
	if err != nil {
		return err
	}
	defer func() { _ = kernel32.Release() }()

	generate, err := kernel32.FindProc("GenerateConsoleCtrlEvent")
	if err != nil {
		return err
	}

	const ctrlBreakEvent = 1
	result, _, callErr := generate.Call(uintptr(ctrlBreakEvent), uintptr(cmd.Process.Pid))
	if result == 0 {
		return callErr
	}
	return nil
}

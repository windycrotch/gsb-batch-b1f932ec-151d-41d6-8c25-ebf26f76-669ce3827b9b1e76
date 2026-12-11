//go:build !windows

package ytdlp

import (
	"os/exec"
	"syscall"
)

// setProcessGroup puts yt-dlp in its own process group so cancellation can
// terminate the downloader and any child processes together.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroup sends SIGKILL to the whole group (negative pid).
func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

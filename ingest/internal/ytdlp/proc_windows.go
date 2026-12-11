//go:build windows

package ytdlp

import "os/exec"

// Process groups are a POSIX concept. On Windows CommandContext terminates the
// spawned yt-dlp process when the context is cancelled; killProcessGroup is
// the explicit backstop used by the download watcher.
func setProcessGroup(_ *exec.Cmd) {}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

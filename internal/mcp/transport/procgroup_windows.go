//go:build windows

package transport

import (
	"context"
	"os/exec"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// treeJobs tracks the job object assigned to each stdio target's root
// process. A job with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE reaps every
// process assigned to it - including helpers the target spawned after the
// assignment - when the scan closes the session or the process exits.
var (
	treeMu   sync.Mutex
	treeJobs = map[*exec.Cmd]windows.Handle{}
)

// setProcessGroup is the pre-start hook. Go's exec.Cmd does not expose the
// proc-thread attribute list needed to join a job at CreateProcess time, so
// the job is created and assigned in attachProcessGroup immediately after
// Start; killProcessGroup additionally walks the tree with taskkill so a
// helper spawned in that short window is still reaped.
func setProcessGroup(*exec.Cmd) {}

// attachProcessGroup creates a kill-on-close job and assigns the started
// root process to it. Failures are non-fatal: killProcessGroup's taskkill
// tree walk remains the backstop.
func attachProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	proc, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
		false,
		uint32(cmd.Process.Pid),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	defer windows.CloseHandle(proc)
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	treeMu.Lock()
	treeJobs[cmd] = job
	treeMu.Unlock()
}

// killProcessGroup terminates the target's whole process tree and releases
// the job handle. The job terminates every member and, with
// KILL_ON_JOB_CLOSE, any survivor when the handle closes; taskkill /T walks
// the parent-child tree at kill time for processes outside the job (for
// example a helper spawned before assignment).
func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	pid := cmd.Process.Pid

	treeMu.Lock()
	job := treeJobs[cmd]
	delete(treeJobs, cmd)
	treeMu.Unlock()

	if job != 0 {
		_ = windows.TerminateJobObject(job, 1)
		_ = windows.CloseHandle(job)
	}

	killTreeWithTaskkill(pid)
}

// killTreeWithTaskkill asks the system task manager to force-kill pid and
// all of its descendants. A bounded context keeps a wedged taskkill from
// delaying scan shutdown; a missing or already-exited tree is not an error.
func killTreeWithTaskkill(pid int) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	kill := exec.CommandContext(ctx, "taskkill", "/F", "/T", "/PID", strconv.Itoa(pid))
	_ = kill.Run()
}

//go:build windows

package transport

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/devlab-group/mcp-scanner/pkg/model"
	"golang.org/x/sys/windows"
)

// This test proves the Windows reaper ends a stdio target's whole process
// tree on Close, not just the direct child. The target command is the test
// binary itself re-executed in helper mode: the parent helper starts a child
// that sleeps until killed and records its pid. The scanner's job object /
// taskkill tree walk must reap both when the session closes.
//
// The same mechanism on Unix is covered by procgroup_unix_test.go with a
// shell script; this is the Windows counterpart the task's resource-release
// acceptance requires on the win32 host.

const treeHelperEnv = "MCP_SCANNER_TREE_HELPER"
const treePIDFileEnv = "MCP_SCANNER_TREE_PIDFILE"

func TestStdioCloseReapsWindowsProcessTree(t *testing.T) {
	if mode := os.Getenv(treeHelperEnv); mode != "" {
		runWindowsTreeHelper(mode)
		return
	}

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	target := model.Target{
		Kind:    model.TargetStdio,
		Command: exe,
		Args:    []string{"-test.run=^TestStdioCloseReapsWindowsProcessTree$"},
		Env: map[string]string{
			treeHelperEnv:  "parent",
			treePIDFileEnv: pidFile,
			// The re-executed test binary is a normal Windows process and
			// expects the system root in its environment block.
			"SystemRoot": os.Getenv("SystemRoot"),
		},
	}
	tr, _, err := New(target, KindStdio, Policy{})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := tr.Connect(context.Background())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	childPID := waitForPIDFile(t, pidFile, 10*time.Second)
	if alive, detail := waitProcessAlive(t, childPID, 2*time.Second); !alive {
		_ = conn.Close()
		t.Fatalf("helper child %d was not alive before Close (%s); child log:\n%s",
			childPID, detail, readChildLog(pidFile))
	} else {
		t.Logf("helper child %d is alive (%s)", childPID, detail)
	}

	if err := conn.Close(); err != nil {
		t.Logf("conn.Close returned: %v (tree reaping still asserted)", err)
	}

	if !waitProcessDead(childPID, 10*time.Second) {
		t.Fatalf("helper child %d still runs after session Close: process tree was not reaped", childPID)
	}
}

// runWindowsTreeHelper is the re-executed test binary's helper entry point.
// Parent mode spawns the sleeping child and records its pid; child mode
// sleeps until the reaper kills it. A bare select{} would trip the Go
// runtime's all-goroutines-asleep deadlock detector, so the child parks on
// a long sleep instead.
func runWindowsTreeHelper(mode string) {
	if mode == "child" {
		for {
			time.Sleep(time.Hour)
		}
	}
	pidFile := os.Getenv(treePIDFileEnv)
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper: executable:", err)
		os.Exit(2)
	}
	child := exec.Command(exe, "-test.run=^TestStdioCloseReapsWindowsProcessTree$")
	child.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"SystemRoot=" + os.Getenv("SystemRoot"),
		treeHelperEnv + "=child",
	}
	// Capture the re-executed child's test output so a helper startup failure
	// (flag parsing, deadlock detector, ...) is diagnosable from the test.
	if pidFile != "" {
		if lf, err := os.Create(pidFile + ".child.log"); err == nil {
			child.Stdout = lf
			child.Stderr = lf
			defer lf.Close()
		}
	}
	if err := child.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "helper: start child:", err)
		os.Exit(2)
	}
	if pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o644)
	}
	// The scanner reaps this parent (the transport's root process) on Close;
	// waiting here is only for the case the test is run manually.
	_ = child.Wait()
}

func readChildLog(pidFile string) string {
	b, err := os.ReadFile(pidFile + ".child.log")
	if err != nil {
		return "<no child log: " + err.Error() + ">"
	}
	return string(b)
}

// processAliveDetail probes a process with a zero-timeout wait and reports the
// raw wait state so probe failures are distinguishable from a dead child.
func processAliveDetail(pid int) (bool, string) {
	// WaitForSingleObject requires SYNCHRONIZE in addition to the query right.
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false, "OpenProcess: " + err.Error()
	}
	defer windows.CloseHandle(h)
	state, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		return false, fmt.Sprintf("WaitForSingleObject state=0x%x err=%v", state, err)
	}
	// WAIT_TIMEOUT (0x102) means the process is still running;
	// WAIT_OBJECT_0 (0) means its handle is signalled (it has exited).
	return state == 0x102, fmt.Sprintf("wait_state=0x%x", state)
}

func waitProcessAlive(t *testing.T, pid int, timeout time.Duration) (bool, string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var detail string
	for time.Now().Before(deadline) {
		var alive bool
		alive, detail = processAliveDetail(pid)
		if alive {
			return true, detail
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false, detail
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(string(b)); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pid file %s", path)
	return 0
}

func waitProcessDead(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if alive, _ := processAliveDetail(pid); !alive {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	alive, _ := processAliveDetail(pid)
	return !alive
}

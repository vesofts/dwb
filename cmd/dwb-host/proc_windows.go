//go:build windows

package main

// Process and signal helpers for Windows hosts. The desktop engine runs the
// session processes as the current user; no elevated rights are involved.

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/windows"
)

const (
	createDetached      = 0x00000008 // DETACHED_PROCESS
	createNewProcessGrp = 0x00000200 // CREATE_NEW_PROCESS_GROUP
	stillActive         = 259        // GetExitCodeProcess: the process has not exited
)

// detachAttr starts a headless host without a console window of its own and
// in its own process group, so it outlives the engine that started it.
func detachAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: createDetached | createNewProcessGrp}
}

func pidAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}

// killTree ends the process and its children via taskkill; Windows has no
// group-TERM equivalent, so the forced kill is the working path.
func killTree(pid int, force bool) {
	if !force {
		if c := exec.Command("taskkill", "/T", "/PID", itoa(pid)); c.Run() == nil {
			return
		}
	}
	_ = exec.Command("taskkill", "/F", "/T", "/PID", itoa(pid)).Run()
}

func itoa(n int) string {
	return strconv.Itoa(n)
}

func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err != nil {
		return 1
	}
	return 0
}

func termSignals() []os.Signal {
	return []os.Signal{os.Interrupt}
}

// notifyResize: console resize events are not wired in phase 1.
func notifyResize(chan os.Signal) {}

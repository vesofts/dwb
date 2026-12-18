//go:build !windows

package main

// Process and signal helpers for Unix hosts.

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

// detachAttr detaches a spawned headless host into its own session, so it
// outlives the engine that started it.
func detachAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}

func pidAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// killTree terminates a process group: first politely, then forcibly.
func killTree(pid int, force bool) {
	sig := syscall.SIGTERM
	if force {
		sig = syscall.SIGKILL
	}
	if err := syscall.Kill(-pid, sig); err != nil {
		_ = syscall.Kill(pid, sig)
	}
}

// exitCode turns a cmd.Wait error into a command's exit status; signals map
// to 128+n like a shell would report.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	if err != nil {
		return 1
	}
	return 0
}

func termSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
}

// notifyResize wires SIGWINCH to the terminal UI; other platforms ignore it.
func notifyResize(ch chan os.Signal) {
	signal.Notify(ch, syscall.SIGWINCH)
}

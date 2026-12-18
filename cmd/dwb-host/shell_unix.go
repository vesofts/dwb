//go:build !windows

package main

// The command shell the agent's `dwb bash` runs through.

import (
	"os/exec"
	"syscall"
)

const shellHint = "bash"

// shellCommand builds the command that runs script in the session directory.
// Its own process group lets timeouts kill the whole tree.
func shellCommand(script, dir string) *exec.Cmd {
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

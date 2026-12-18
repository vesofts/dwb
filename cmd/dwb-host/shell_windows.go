//go:build windows

package main

// On Windows, `dwb bash <script>` runs through Windows PowerShell 5.1, which
// every supported Windows has. The script goes in over stdin (-Command -) so
// quoting and the command-line length limit never mangle it; UTF-8 output is
// switched on first so non-ASCII paths and text survive the OEM codepage.

import (
	"os/exec"
	"strings"
)

const shellHint = "powershell"

const shellPrelude = "[Console]::OutputEncoding=[System.Text.Encoding]::UTF8\n"

func shellCommand(script, dir string) *exec.Cmd {
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "-")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(shellPrelude + script + "\n")
	return cmd
}

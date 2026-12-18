//go:build windows

package main

// The engine's control endpoint on Windows: a named pipe, access limited to
// the user the engine runs as. The app connects with Node's
// http.request({socketPath: pipe}) like it does with Unix sockets.

import (
	"net"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const pipeName = "dwb-engine"

func controlEndpoint() string {
	return `\\.\pipe\` + pipeName
}

func listenControl(endpoint string) (net.Listener, error) {
	sddl := "D:P(A;;GA;;;" + currentUserSID() + ")"
	return winio.ListenPipe(endpoint, &winio.PipeConfig{SecurityDescriptor: sddl})
}

func cleanupControl(string) {}

// currentUserSID renders the engine user's SID for the pipe's security
// descriptor, so other local accounts cannot even open the pipe.
func currentUserSID() string {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return "SY" // unreachable in practice; fall back to System
	}
	defer token.Close()
	u, err := token.GetTokenUser()
	if err != nil {
		return "SY"
	}
	return u.User.Sid.String()
}

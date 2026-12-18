//go:build !windows

package main

// The engine's control endpoint on Unix: a Unix domain socket.

import (
	"net"
	"os"
)

// controlEndpoint returns the socket path advertised to the app.
func controlEndpoint() string {
	return engineFile("engine.sock")
}

func listenControl(endpoint string) (net.Listener, error) {
	_ = os.Remove(endpoint) // stale socket from a crashed engine
	return net.Listen("unix", endpoint)
}

func cleanupControl(endpoint string) {
	_ = os.Remove(endpoint)
}

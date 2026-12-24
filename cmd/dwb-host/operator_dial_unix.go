//go:build !windows

package main

import (
	"context"
	"fmt"
	"net"
)

func dialOperator(ctx context.Context, ep operatorEndpoint) (net.Conn, error) {
	if ep.Kind != "unix" {
		return nil, fmt.Errorf("operator endpoint kind %q is not supported here", ep.Kind)
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", ep.Path)
}

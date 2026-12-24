//go:build windows

package main

import (
	"context"
	"fmt"
	"net"

	"github.com/Microsoft/go-winio"
)

func dialOperator(ctx context.Context, ep operatorEndpoint) (net.Conn, error) {
	if ep.Kind != "pipe" {
		return nil, fmt.Errorf("operator endpoint kind %q is not supported here", ep.Kind)
	}
	return winio.DialPipeContext(ctx, ep.Path)
}

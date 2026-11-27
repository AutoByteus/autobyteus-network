//go:build !windows

// Package callersocket reaches the AutoByteus node's caller socket: a Unix socket on macOS and Linux, a named pipe
// on Windows (the node makes it; its path comes from the server part's ctx.privateNetwork.callerSocketPath).
package callersocket

import (
	"context"
	"net"
)

// Dial opens a connection to the caller socket at path.
func Dial(ctx context.Context, path string) (net.Conn, error) {
	var dialer net.Dialer
	return dialer.DialContext(ctx, "unix", path)
}

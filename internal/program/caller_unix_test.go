//go:build !windows

package program

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// listenCaller makes a caller socket as the node does: a Unix socket (a short folder keeps it under the path limit).
func listenCaller(t *testing.T) (string, net.Listener) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "abn-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "caller.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	return path, listener
}

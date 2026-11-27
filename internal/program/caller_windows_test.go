//go:build windows

package program

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"testing"

	"github.com/Microsoft/go-winio"
)

// listenCaller makes a caller pipe as the node does on Windows: a named pipe new for each start.
func listenCaller(t *testing.T) (string, net.Listener) {
	t.Helper()
	random := make([]byte, 12)
	rand.Read(random)
	path := `\\.\pipe\autobyteus-private-network-test-` + hex.EncodeToString(random)
	listener, err := winio.ListenPipe(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	return path, listener
}

// Package handover gives each connection that arrives on the private network to the AutoByteus node, over the node's
// caller socket: first one line naming the caller the network proved, then the connection's bytes both ways.
//
//	AUTOBYTEUS-CALLER {"machine":"<stable machine ID>","account":"<login>"|null,"ip":"100.x.y.z"}\n
//
// A connection whose caller the network cannot name is closed; nothing reaches the node for it.
package handover

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

// WhoIsTimeout bounds asking the network who a connection comes from.
const WhoIsTimeout = 5 * time.Second

// DialTimeout bounds reaching the node's caller socket.
const DialTimeout = 5 * time.Second

// Caller is who the network says a connection comes from.
type Caller struct {
	Machine string  `json:"machine"`
	Account *string `json:"account"`
	IP      string  `json:"ip"`
}

// WhoIs names the caller at a remote address ("ip:port").
type WhoIs func(ctx context.Context, remoteAddr string) (Caller, error)

// DialNode opens a connection to the node's caller socket.
type DialNode func(ctx context.Context) (net.Conn, error)

// Preamble is the line written before a connection's bytes.
func Preamble(caller Caller) ([]byte, error) {
	if caller.Machine == "" || caller.IP == "" {
		return nil, errors.New("a caller needs a machine and an address")
	}
	body, err := json.Marshal(caller)
	if err != nil {
		return nil, err
	}
	return append(append([]byte("AUTOBYTEUS-CALLER "), body...), '\n'), nil
}

// Serve hands over every connection the listener accepts, until it is closed.
func Serve(ctx context.Context, listener net.Listener, whois WhoIs, dial DialNode, logf func(string, ...any)) error {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go handOver(ctx, conn, whois, dial, logf)
	}
}

func handOver(ctx context.Context, conn net.Conn, whois WhoIs, dial DialNode, logf func(string, ...any)) {
	askCtx, cancel := context.WithTimeout(ctx, WhoIsTimeout)
	caller, err := whois(askCtx, conn.RemoteAddr().String())
	cancel()
	if err != nil {
		logf("handover: a connection from %s was closed: its caller is not known (%v)", conn.RemoteAddr(), err)
		conn.Close()
		return
	}
	line, err := Preamble(caller)
	if err != nil {
		logf("handover: a connection from %s was closed: %v", conn.RemoteAddr(), err)
		conn.Close()
		return
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, DialTimeout)
	node, err := dial(dialCtx)
	cancelDial()
	if err != nil {
		logf("handover: the node's caller socket could not be reached: %v", err)
		conn.Close()
		return
	}
	if _, err := node.Write(line); err != nil {
		conn.Close()
		node.Close()
		return
	}
	Splice(conn, node)
}

type closeWriter interface{ CloseWrite() error }

// Splice copies both ways until both directions end, passing each end of input on as a half-close, then closes both.
func Splice(a, b net.Conn) {
	var both sync.WaitGroup
	both.Add(2)
	copyOneWay := func(to, from net.Conn) {
		defer both.Done()
		_, _ = io.Copy(to, from)
		if half, ok := to.(closeWriter); ok {
			_ = half.CloseWrite()
		} else {
			_ = to.Close()
		}
	}
	go copyOneWay(a, b)
	go copyOneWay(b, a)
	both.Wait()
	a.Close()
	b.Close()
}

package handover

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPreamble(t *testing.T) {
	account := "ryan@example.com"
	line, err := Preamble(Caller{Machine: "nKxQ7CNTRL", Account: &account, IP: "100.88.10.10"})
	if err != nil || string(line) != `AUTOBYTEUS-CALLER {"machine":"nKxQ7CNTRL","account":"ryan@example.com","ip":"100.88.10.10"}`+"\n" {
		t.Fatalf("%q %v", line, err)
	}
	line, _ = Preamble(Caller{Machine: "tagged", IP: "100.88.10.11"})
	if string(line) != `AUTOBYTEUS-CALLER {"machine":"tagged","account":null,"ip":"100.88.10.11"}`+"\n" {
		t.Fatalf("a tagged machine has no account: %q", line)
	}
	if _, err := Preamble(Caller{IP: "100.1.1.1"}); err == nil {
		t.Fatal("a caller without a machine has no preamble")
	}
}

// node is a stand-in AutoByteus node behind its caller socket (a local TCP listener here; the socket kind is the
// callersocket package's): it reads the preamble, echoes what follows in upper case, and reports the preamble.
func startNode(t *testing.T) (DialNode, <-chan string, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	preambles := make(chan string, 4)
	var dials atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				line, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				preambles <- line
				rest, _ := io.ReadAll(reader)
				conn.Write([]byte(strings.ToUpper(string(rest))))
			}()
		}
	}()
	dial := func(ctx context.Context) (net.Conn, error) {
		dials.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, "tcp", listener.Addr().String())
	}
	return dial, preambles, &dials
}

func startHandover(t *testing.T, whois WhoIs, dial DialNode) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); listener.Close() })
	go Serve(ctx, listener, whois, dial, t.Logf)
	return listener.Addr().String()
}

func TestAConnectionReachesTheNodeWithItsCaller(t *testing.T) {
	dial, preambles, _ := startNode(t)
	account := "bob@example.com"
	var asked string
	address := startHandover(t, func(_ context.Context, remote string) (Caller, error) {
		asked = remote
		return Caller{Machine: "machine-bob", Account: &account, IP: "100.88.80.81"}, nil
	}, dial)
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte("get /rest/health"))
	conn.(*net.TCPConn).CloseWrite()
	reply, _ := io.ReadAll(conn)
	conn.Close()
	if string(reply) != "GET /REST/HEALTH" {
		t.Fatalf("the node's answer (both ways, half-close passed on): %q", reply)
	}
	if got := <-preambles; got != `AUTOBYTEUS-CALLER {"machine":"machine-bob","account":"bob@example.com","ip":"100.88.80.81"}`+"\n" {
		t.Fatalf("preamble: %q", got)
	}
	if asked != conn.LocalAddr().String() {
		t.Fatalf("WhoIs is asked about the connection's own remote address: %q, not %q", asked, conn.LocalAddr())
	}
}

func TestAnUnknownCallerNeverReachesTheNode(t *testing.T) {
	dial, _, dials := startNode(t)
	address := startHandover(t, func(context.Context, string) (Caller, error) { return Caller{}, errors.New("no such peer") }, dial)
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the connection should be closed at once: %v", err)
	}
	if dials.Load() != 0 {
		t.Fatal("the node's socket must not be dialed for an unknown caller")
	}
}

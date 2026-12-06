package relay

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// peer is a stand-in machine of the network: an HTTP server on a local port that the test dialer reaches for every
// private address, recording what was asked.
type peer struct {
	port     int
	mu       sync.Mutex
	dialed   []string
	requests []*http.Request
}

func startPeer(t *testing.T) *peer {
	t.Helper()
	p := &peer{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p.port = listener.Addr().(*net.TCPAddr).Port
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.requests = append(p.requests, r.Clone(context.Background()))
		p.mu.Unlock()
		fmt.Fprintf(w, "path=%s host=%s proxyauth=%q", r.URL.RequestURI(), r.Host, r.Header.Get("Proxy-Authorization"))
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return p
}

func (p *peer) dial(ctx context.Context, network, address string) (net.Conn, error) {
	p.mu.Lock()
	p.dialed = append(p.dialed, address)
	p.mu.Unlock()
	var d net.Dialer
	return d.DialContext(ctx, network, fmt.Sprintf("127.0.0.1:%d", p.port))
}

func startRelay(t *testing.T, dial Dialer) *Relay {
	t.Helper()
	credential, err := NewCredential()
	if err != nil {
		t.Fatal(err)
	}
	r := New(credential, dial, t.Logf)
	if err := r.Listen(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func basic(password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(User+":"+password))
}

// connect sends a raw CONNECT and returns the status line and the tunnel.
func connect(t *testing.T, r *Relay, target, authorization string) (string, net.Conn) {
	t.Helper()
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", r.Port()))
	if err != nil {
		t.Fatal(err)
	}
	request := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
	if authorization != "" {
		request += "Proxy-Authorization: " + authorization + "\r\n"
	}
	if _, err := io.WriteString(conn, request+"\r\n"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 200 {
		conn.Close()
		return response.Status + " " + response.Header.Get("Proxy-Authenticate"), nil
	}
	return response.Status, &bufferedConn{Conn: conn, reader: reader}
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func TestCredentialAndTargets(t *testing.T) {
	p := startPeer(t)
	r := startRelay(t, p.dial)
	if status, _ := connect(t, r, "100.88.80.80:8000", ""); !strings.HasPrefix(status, "407") || !strings.Contains(status, `Basic realm="AutoByteus Tailscale"`) {
		t.Fatalf("no credential: %s", status)
	}
	if status, _ := connect(t, r, "100.88.80.80:8000", basic("wrong")); !strings.HasPrefix(status, "407") {
		t.Fatalf("wrong credential: %s", status)
	}
	if status, _ := connect(t, r, "100.88.80.80:8000", "Basic "+base64.StdEncoding.EncodeToString([]byte("someone:"+r.Credential()))); !strings.HasPrefix(status, "407") {
		t.Fatalf("wrong user: %s", status)
	}
	for _, target := range []string{"127.0.0.1:29695", "192.168.2.124:8001", "8.8.8.8:443", "example.com:80", "ryan-ai-linux:8000", "100.128.0.1:8000"} {
		if status, _ := connect(t, r, target, basic(r.Credential())); !strings.HasPrefix(status, "403") {
			t.Fatalf("%s is not a private-network address, but: %s", target, status)
		}
	}
	if len(p.dialed) != 0 {
		t.Fatalf("nothing outside the private network is ever dialed: %v", p.dialed)
	}
}

func TestConnectTunnelsBothWays(t *testing.T) {
	p := startPeer(t)
	r := startRelay(t, p.dial)
	status, tunnel := connect(t, r, "100.88.80.80:8000", basic(r.Credential()))
	if !strings.HasPrefix(status, "200") {
		t.Fatalf("CONNECT: %s", status)
	}
	defer tunnel.Close()
	fmt.Fprintf(tunnel, "GET /rest/remote/info?x=1 HTTP/1.1\r\nHost: 100.88.80.80:8000\r\nConnection: close\r\n\r\n")
	body, _ := io.ReadAll(tunnel)
	if !strings.Contains(string(body), "path=/rest/remote/info?x=1 host=100.88.80.80:8000") {
		t.Fatalf("through the tunnel: %s", body)
	}
	// IPv6 private addresses too.
	if status, tunnel := connect(t, r, "[fd7a:115c:a1e0::5]:8000", basic(r.Credential())); !strings.HasPrefix(status, "200") {
		t.Fatalf("IPv6: %s", status)
	} else {
		tunnel.Close()
	}
	if p.dialed[0] != "100.88.80.80:8000" || p.dialed[1] != "[fd7a:115c:a1e0::5]:8000" {
		t.Fatalf("dialed: %v", p.dialed)
	}
}

func TestAbsoluteFormForwardsWithoutTheCredential(t *testing.T) {
	p := startPeer(t)
	r := startRelay(t, p.dial)
	proxy, _ := url.Parse(fmt.Sprintf("http://%s:%s@127.0.0.1:%d", User, r.Credential(), r.Port()))
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 10 * time.Second}
	response, err := client.Get("http://100.88.80.80:8000/rest/health?a=b")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || string(body) != `path=/rest/health?a=b host=100.88.80.80:8000 proxyauth=""` {
		t.Fatalf("forwarded: %d %s", response.StatusCode, body)
	}
	denied := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 10 * time.Second}
	response, err = denied.Get("http://192.168.2.124:8001/")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("a LAN address is not forwarded: %d", response.StatusCode)
	}
	noCredential := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", r.Port())})}}
	response, err = noCredential.Get("http://100.88.80.80:8000/")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("no credential: %d", response.StatusCode)
	}
}

func TestEachStartHasItsOwnCredentialAndCloseEndsTunnels(t *testing.T) {
	a, _ := NewCredential()
	b, _ := NewCredential()
	if a == b || len(a) != 43 {
		t.Fatalf("credentials: %q %q", a, b)
	}
	p := startPeer(t)
	r := startRelay(t, p.dial)
	_, tunnel := connect(t, r, "100.88.80.80:8000", basic(r.Credential()))
	closed := make(chan struct{})
	go func() { _ = r.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits for an idle tunnel forever")
	}
	tunnel.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := tunnel.Read(make([]byte, 1)); err == nil {
		t.Fatal("the tunnel should be closed with the relay")
	}
}

// Package relay is the program's network relay: an HTTP proxy on 127.0.0.1 through which the AutoByteus node and the
// desktop reach the private addresses of the network. It takes only its own credential (Basic, user "autobyteus",
// new at every start) and goes only to private-network addresses (100.64.0.0/10, fd7a:115c:a1e0::/48), never to a
// name or another address. Both proxy forms are served:
//
//   - CONNECT host:port (the node's peer connector, TLS and WebSocket from the desktop): a raw tunnel;
//   - an absolute-form request, GET http://100.x.y.z:8000/… (the desktop's windows for http://): forwarded.
package relay

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// User is the Basic user name of the relay's credential.
const User = "autobyteus"

// Realm is named in the 407 challenge (the desktop answers it from its login event).
const Realm = "AutoByteus Tailscale"

// DialTimeout bounds opening a connection to a private address.
const DialTimeout = 10 * time.Second

var (
	tailnetIPv4 = netip.MustParsePrefix("100.64.0.0/10")
	tailnetIPv6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// IsPrivateNetworkAddress says whether addr is an address of the private network.
func IsPrivateNetworkAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	return tailnetIPv4.Contains(addr) || tailnetIPv6.Contains(addr)
}

// Dialer opens a connection on the private network.
type Dialer func(ctx context.Context, network, address string) (net.Conn, error)

// NewCredential makes a credential for one start: 32 random bytes, base64url.
func NewCredential() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// Relay is one running relay.
type Relay struct {
	credential string
	dial       Dialer
	logf       func(string, ...any)
	forward    *httputil.ReverseProxy
	transport  *http.Transport
	server     *http.Server
	listener   net.Listener
	// mu guards closed and every tunnels.Add, so no tunnel is added once Close waits for them.
	mu        sync.Mutex
	closed    bool
	tunnels   sync.WaitGroup
	closeOnce sync.Once
	done      chan struct{}
}

// New makes a relay that opens its connections with dial.
func New(credential string, dial Dialer, logf func(string, ...any)) *Relay {
	r := &Relay{credential: credential, dial: dial, logf: logf, done: make(chan struct{})}
	r.transport = &http.Transport{
		Proxy:                 nil,
		DialContext:           r.dialPrivate,
		ForceAttemptHTTP2:     false,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 0,
	}
	r.forward = &httputil.ReverseProxy{
		Rewrite: func(out *httputil.ProxyRequest) {
			out.Out.URL = out.In.URL
			out.Out.Host = out.In.Host
			out.Out.RequestURI = ""
		},
		Transport: r.transport,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, "the private address could not be reached: "+err.Error(), http.StatusBadGateway)
		},
	}
	return r
}

// Listen starts serving on 127.0.0.1 at a free port.
func (r *Relay) Listen() error {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	r.listener = listener
	r.server = &http.Server{Handler: r, ReadHeaderTimeout: 30 * time.Second}
	go func() {
		if err := r.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			r.logf("relay: stopped: %v", err)
		}
	}()
	return nil
}

// Port is where the relay listens.
func (r *Relay) Port() int { return r.listener.Addr().(*net.TCPAddr).Port }

// Credential is this start's credential.
func (r *Relay) Credential() string { return r.credential }

// Close stops the relay and every tunnel through it.
func (r *Relay) Close() error {
	var err error
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()
		close(r.done)
		if r.server != nil {
			err = r.server.Close()
		}
		r.transport.CloseIdleConnections()
	})
	r.tunnels.Wait()
	return err
}

func (r *Relay) authorized(req *http.Request) bool {
	header := req.Header.Get("Proxy-Authorization")
	const prefix = "Basic "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(header[len(prefix):]))
	if err != nil {
		return false
	}
	user, password, ok := strings.Cut(string(decoded), ":")
	return ok && user == User && subtle.ConstantTimeCompare([]byte(password), []byte(r.credential)) == 1
}

// target reads a host:port that must be a private-network address (no names: nothing is looked up).
func target(hostport string) (string, error) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return "", fmt.Errorf("not a host and port: %q", hostport)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !IsPrivateNetworkAddress(addr) {
		return "", fmt.Errorf("%s is not an address of the private network", host)
	}
	return net.JoinHostPort(addr.Unmap().String(), port), nil
}

func (r *Relay) dialPrivate(ctx context.Context, network, address string) (net.Conn, error) {
	checked, err := target(address)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, DialTimeout)
	defer cancel()
	return r.dial(ctx, network, checked)
}

// ServeHTTP answers one proxy request.
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(req) {
		w.Header().Set("Proxy-Authenticate", fmt.Sprintf("Basic realm=%q", Realm))
		http.Error(w, "the relay's credential is needed", http.StatusProxyAuthRequired)
		return
	}
	if req.Method == http.MethodConnect {
		r.tunnel(w, req)
		return
	}
	if !req.URL.IsAbs() || req.URL.Scheme != "http" {
		http.Error(w, "the relay forwards http:// requests to private addresses, and tunnels CONNECT", http.StatusBadRequest)
		return
	}
	if _, err := target(req.URL.Host); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	req.Header.Del("Proxy-Authorization")
	req.Header.Del("Proxy-Connection")
	r.forward.ServeHTTP(w, req)
}

func (r *Relay) tunnel(w http.ResponseWriter, req *http.Request) {
	checked, err := target(req.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	upstream, err := r.dialPrivate(req.Context(), "tcp", checked)
	if err != nil {
		http.Error(w, "the private address could not be reached: "+err.Error(), http.StatusBadGateway)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "this connection cannot be tunnelled", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		client.Close()
		upstream.Close()
		return
	}
	r.tunnels.Add(1)
	r.mu.Unlock()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		client.Close()
		upstream.Close()
		r.tunnels.Done()
		return
	}
	go func() {
		defer r.tunnels.Done()
		splice(client, buffered.Reader, upstream, r.done)
	}()
}

type closeWriter interface{ CloseWrite() error }

// splice copies both ways (the client's already buffered bytes first) until both end or the relay closes.
func splice(client net.Conn, clientBuffered *bufio.Reader, upstream net.Conn, done <-chan struct{}) {
	finished := make(chan struct{})
	var both sync.WaitGroup
	both.Add(2)
	go func() {
		defer both.Done()
		_, _ = io.Copy(upstream, clientBuffered)
		if half, ok := upstream.(closeWriter); ok {
			_ = half.CloseWrite()
		}
	}()
	go func() {
		defer both.Done()
		_, _ = io.Copy(client, upstream)
		if half, ok := client.(closeWriter); ok {
			_ = half.CloseWrite()
		}
	}()
	go func() { both.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-done:
	}
	client.Close()
	upstream.Close()
	<-finished
}

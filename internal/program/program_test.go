package program

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"tailscale.com/net/netns"
	"tailscale.com/tailcfg"
	"tailscale.com/tstest/integration"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/logger"
)

// The whole program against an in-process coordination server (Tailscale's testcontrol, with its own DERP and STUN):
// sign-in by link and by auth key, device approval, expiry, the machine list, the relay (both proxy forms) and the
// hand-over with the caller the network proves. Driven exactly as the server part drives it: JSON lines on stdin and
// stdout. Nothing here reaches Tailscale's real service.

func startControl(t *testing.T, configure func(*testcontrol.Server)) (string, *testcontrol.Server) {
	t.Helper()
	netns.SetEnabled(false)
	t.Cleanup(func() { netns.SetEnabled(true) })
	control := &testcontrol.Server{
		DERPMap:        integration.RunDERPAndSTUN(t, logger.Discard, "127.0.0.1"),
		DNSConfig:      &tailcfg.DNSConfig{Proxied: true},
		MagicDNSDomain: "tail-scale.ts.net",
	}
	if configure != nil {
		configure(control)
	}
	control.HTTPTestServer = httptest.NewUnstartedServer(control)
	control.HTTPTestServer.Start()
	t.Cleanup(control.HTTPTestServer.Close)
	return control.HTTPTestServer.URL, control
}

// node is a stand-in AutoByteus node on a caller socket: it answers each handed-over HTTP request with the preamble
// line it got.
func startNode(t *testing.T) string {
	t.Helper()
	path, listener := listenCaller(t)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				preamble, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				request, err := http.ReadRequest(reader)
				if err != nil {
					return
				}
				body := strings.TrimPrefix(strings.TrimSuffix(preamble, "\n"), "AUTOBYTEUS-CALLER ")
				fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nX-Path: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
					request.URL.RequestURI(), len(body), body)
			}()
		}
	}()
	return path
}

type reply struct {
	ID     string          `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Event string `json:"event"`
}

// running is one program driven over its stdin/stdout.
type running struct {
	t          *testing.T
	stdin      *io.PipeWriter
	mu         sync.Mutex
	waiting    map[string]chan reply
	events     chan string
	next       int
	transcript strings.Builder
	done       chan error
}

func startProgram(t *testing.T, controlURL, hostname string) *running {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	r := &running{t: t, stdin: stdinW, waiting: map[string]chan reply{}, events: make(chan string, 256), done: make(chan error, 1)}
	config := Config{StateDir: t.TempDir(), Hostname: hostname, CallerSocket: startNode(t), ControlURL: controlURL, Version: "test", Logf: t.Logf}
	go func() { r.done <- Run(context.Background(), config, stdinR, stdoutW); stdoutW.Close() }()
	go func() {
		scanner := bufio.NewScanner(stdoutR)
		for scanner.Scan() {
			r.mu.Lock()
			r.transcript.WriteString(scanner.Text() + "\n")
			r.mu.Unlock()
			var line reply
			if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
				t.Errorf("stdout carries one JSON object per line, not %q", scanner.Text())
				continue
			}
			if line.Event != "" {
				select {
				case r.events <- line.Event:
				default:
				}
				continue
			}
			r.mu.Lock()
			waiter := r.waiting[line.ID]
			delete(r.waiting, line.ID)
			r.mu.Unlock()
			if waiter != nil {
				waiter <- line
			}
		}
	}()
	t.Cleanup(func() {
		stdinW.Close()
		select {
		case err := <-r.done:
			if err != nil {
				t.Errorf("the program ended with %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Error("the program did not stop when stdin closed")
		}
	})
	select {
	case event := <-r.events:
		if event != "ready" {
			t.Fatalf("the first line is the ready event, not %q", event)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the program did not get ready")
	}
	return r
}

func (r *running) call(action string, input any) reply {
	r.t.Helper()
	r.mu.Lock()
	r.next++
	id := fmt.Sprint(r.next)
	waiter := make(chan reply, 1)
	r.waiting[id] = waiter
	r.mu.Unlock()
	request := map[string]any{"id": id, "action": action}
	if input != nil {
		request["input"] = input
	}
	line, _ := json.Marshal(request)
	if _, err := r.stdin.Write(append(line, '\n')); err != nil {
		r.t.Fatal(err)
	}
	select {
	case answer := <-waiter:
		return answer
	case <-time.After(60 * time.Second):
		r.t.Fatalf("no reply to %s", action)
		return reply{}
	}
}

type statusResult struct {
	State   string `json:"state"`
	Message string `json:"message"`
	Machine *struct {
		Name    string  `json:"name"`
		IP      string  `json:"ip"`
		ID      string  `json:"id"`
		Account *string `json:"account"`
	} `json:"machine"`
}

func (r *running) status() statusResult {
	r.t.Helper()
	answer := r.call("status", nil)
	if !answer.OK {
		r.t.Fatalf("status: %+v", answer.Error)
	}
	var st statusResult
	json.Unmarshal(answer.Result, &st)
	return st
}

func (r *running) waitState(want string) statusResult {
	r.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		st := r.status()
		if st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("state %s, want %s (%s)", st.State, want, st.Message)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (r *running) signIn(control *testcontrol.Server) {
	r.t.Helper()
	answer := r.call("signIn", nil)
	if !answer.OK {
		r.t.Fatalf("signIn: %+v", answer.Error)
	}
	var link struct {
		LoginURL string `json:"loginUrl"`
	}
	json.Unmarshal(answer.Result, &link)
	if !strings.Contains(link.LoginURL, "/auth/") {
		r.t.Fatalf("a sign-in link: %q", link.LoginURL)
	}
	if !control.CompleteAuth(link.LoginURL) {
		r.t.Fatal("the test network did not take the sign-in")
	}
}

type machine struct {
	Name     string  `json:"name"`
	IP       string  `json:"ip"`
	ID       string  `json:"id"`
	Account  *string `json:"account"`
	SharedBy *string `json:"sharedBy"`
	Online   bool    `json:"online"`
}

func (r *running) machines() []machine {
	r.t.Helper()
	answer := r.call("machines", nil)
	if !answer.OK {
		r.t.Fatalf("machines: %+v", answer.Error)
	}
	var list []machine
	json.Unmarshal(answer.Result, &list)
	return list
}

func (r *running) relay() (int, string) {
	r.t.Helper()
	answer := r.call("relay", nil)
	var relay struct {
		Port       int    `json:"port"`
		Credential string `json:"credential"`
	}
	json.Unmarshal(answer.Result, &relay)
	if !answer.OK || relay.Port == 0 || relay.Credential == "" {
		r.t.Fatalf("relay: %+v", answer)
	}
	return relay.Port, relay.Credential
}

// eventually retries an action until it works: the first packets between new machines may race their DERP setup.
func eventually(t *testing.T, what string, try func() error) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		err := try()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func TestSignInMachinesRelayAndHandOver(t *testing.T) {
	controlURL, control := startControl(t, func(c *testcontrol.Server) { c.RequireAuth = true; c.AllOnline = true })
	a := startProgram(t, controlURL, "abx-test-a")
	b := startProgram(t, controlURL, "abx-test-b")

	if st := a.waitState("notJoined"); st.Machine != nil {
		t.Fatalf("not joined: no machine yet: %+v", st)
	}
	if answer := a.call("relay", nil); !answer.OK {
		t.Fatalf("the relay is there from the start: %+v", answer.Error)
	}
	a.signIn(control)
	b.signIn(control)
	aStatus := a.waitState("joined")
	bStatus := b.waitState("joined")
	if aStatus.Machine == nil || aStatus.Machine.Name != "abx-test-a" || !strings.HasPrefix(aStatus.Machine.IP, "100.64.") || aStatus.Machine.ID == "" ||
		aStatus.Machine.Account == nil {
		t.Fatalf("this machine: %+v", aStatus.Machine)
	}
	if answer := a.call("signIn", nil); answer.OK || answer.Error.Code != "ALREADY_JOINED" {
		t.Fatalf("signIn while joined: %+v", answer)
	}

	eventually(t, "B in A's machine list", func() error {
		for _, m := range a.machines() {
			// The test control marks every peer online (AllOnline); machines_test.go covers an offline one.
			if m.ID == bStatus.Machine.ID && m.IP == bStatus.Machine.IP && m.Name == "abx-test-b" && m.Account != nil && m.SharedBy == nil && m.Online {
				return nil
			}
		}
		return fmt.Errorf("%+v", a.machines())
	})

	// Through A's relay to B's private address: B's node gets the request with A's machine as its caller.
	port, credential := a.relay()
	want := fmt.Sprintf(`{"machine":%q,"account":%q,"ip":%q}`, aStatus.Machine.ID, *aStatus.Machine.Account, aStatus.Machine.IP)
	proxy, _ := url.Parse(fmt.Sprintf("http://autobyteus:%s@127.0.0.1:%d", credential, port))
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy), DisableKeepAlives: true}, Timeout: 15 * time.Second}
	eventually(t, "absolute-form through the relay", func() error {
		response, err := client.Get(fmt.Sprintf("http://%s:8000/rest/remote/info?x=1", bStatus.Machine.IP))
		if err != nil {
			return err
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != 200 || string(body) != want || response.Header.Get("X-Path") != "/rest/remote/info?x=1" {
			return fmt.Errorf("%d %s %s", response.StatusCode, response.Header.Get("X-Path"), body)
		}
		return nil
	})
	eventually(t, "CONNECT through the relay", func() error {
		conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return err
		}
		defer conn.Close()
		target := bStatus.Machine.IP + ":8000"
		fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", target, target, basicOf(credential))
		reader := bufio.NewReader(conn)
		response, err := http.ReadResponse(reader, nil)
		if err != nil || response.StatusCode != 200 {
			return fmt.Errorf("CONNECT: %v %v", err, response)
		}
		fmt.Fprintf(conn, "GET /ws/peer-run HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", target)
		inner, err := http.ReadResponse(reader, nil)
		if err != nil {
			return err
		}
		body, _ := io.ReadAll(inner.Body)
		if string(body) != want {
			return fmt.Errorf("inner: %s", body)
		}
		return nil
	})

	// The relay takes only its credential, and goes only to the private network.
	bad, _ := url.Parse(fmt.Sprintf("http://autobyteus:wrong@127.0.0.1:%d", port))
	response, err := (&http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(bad)}}).Get(fmt.Sprintf("http://%s:8000/", bStatus.Machine.IP))
	if err != nil || response.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("a wrong credential: %v %v", err, response)
	}
	response.Body.Close()

	// Leave: not joined; signing in again gives a new link.
	if answer := a.call("leave", nil); !answer.OK {
		t.Fatalf("leave: %+v", answer.Error)
	}
	a.waitState("notJoined")
	if answer := a.call("signIn", nil); !answer.OK {
		t.Fatalf("signIn after leaving: %+v", answer.Error)
	}

	if answer := a.call("dance", nil); answer.OK || answer.Error.Code != "UNKNOWN_ACTION" {
		t.Fatalf("unknown action: %+v", answer)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if strings.Contains(a.transcript.String(), "/auth/") == false {
		t.Fatal("the sign-in link reaches the server part (and only it)")
	}
}

func basicOf(credential string) string {
	return base64Std("autobyteus:" + credential)
}

func TestAuthKeyApprovalAndExpiry(t *testing.T) {
	const key = "tskey-auth-kTEST1CNTRL-0000000000000000000000000000"
	controlURL, control := startControl(t, func(c *testcontrol.Server) {
		c.RequireAuthKey = key
		c.RequireMachineAuth = true
	})
	c := startProgram(t, controlURL, "abx-test-c")
	c.waitState("notJoined")

	if answer := c.call("useAuthKey", map[string]string{"key": "not a key"}); answer.OK || answer.Error.Code != "AUTH_KEY_INVALID" {
		t.Fatalf("not a key: %+v", answer)
	}
	started := time.Now()
	if answer := c.call("useAuthKey", map[string]string{"key": "tskey-auth-kWRONG-1111111111111111111111111111"}); answer.OK || answer.Error.Code != "AUTH_KEY_REFUSED" {
		t.Fatalf("a wrong key: %+v", answer)
	}
	if time.Since(started) > 15*time.Second {
		t.Fatalf("a refused key is answered at once, not after the bound (%v)", time.Since(started))
	}
	if answer := c.call("useAuthKey", map[string]string{"key": key}); !answer.OK {
		t.Fatalf("the key: %+v", answer.Error)
	}
	c.waitState("waitingApproval")
	for _, node := range control.AllNodes() {
		control.CompleteDeviceApproval(controlURL, controlURL+"/admin", &node.Key)
	}
	c.waitState("joined")

	control.SetExpireAllNodes(true)
	c.waitState("expired")

	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.Contains(c.transcript.String(), "kTEST1CNTRL") || strings.Contains(c.transcript.String(), "kWRONG") {
		t.Fatal("an auth key never appears in the program's output")
	}
}

func TestMain(m *testing.M) {
	// tsnet would otherwise take a key from the test runner's environment.
	os.Unsetenv("TS_AUTHKEY")
	os.Exit(m.Run())
}

func base64Std(text string) string { return base64.StdEncoding.EncodeToString([]byte(text)) }

package main

// The built program as its server part runs it: a separate process, built with the release flags (README: CGO off,
// -trimpath, -tags ts_omit_logtail,ts_omit_peerapiserver), driven in JSON lines on stdin/stdout against Tailscale's in-process test control.
// internal/program's tests call program.Run in the test process; these cover what only the process shows: the flags
// and exit codes, the environment's auth keys ignored, stdout carrying only JSON lines, stopping on stdin closed and on
// SIGTERM, a restart rejoining by itself, and that the release build has no log upload to Tailscale in it.

import (
	"bufio"
	"bytes"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"tailscale.com/tailcfg"
	"tailscale.com/tstest/integration"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/logger"
)

var (
	buildOnce sync.Once
	built     string
	buildErr  error
)

// releaseBinary builds this command once, with the README's release flags.
func releaseBinary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "abn-cmd-test-")
		if err != nil {
			buildErr = err
			return
		}
		built = filepath.Join(dir, "autobyteus-tailscale")
		if runtime.GOOS == "windows" {
			built += ".exe"
		}
		build := exec.Command("go", "build", "-trimpath", "-tags", releaseTags, "-o", built, ".")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("%v: %s", err, out)
		}
	})
	if buildErr != nil {
		t.Fatalf("building the program: %v", buildErr)
	}
	return built
}

func TestMain(m *testing.M) {
	code := m.Run()
	if built != "" {
		os.RemoveAll(filepath.Dir(built))
	}
	os.Exit(code)
}

func exitCode(err error) int {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

func TestFlagsAndExitCodes(t *testing.T) {
	bin := releaseBinary(t)
	out, err := exec.Command(bin, "--version").Output()
	if exitCode(err) != 0 || strings.TrimSpace(string(out)) != "dev" {
		t.Fatalf("--version: %q, %v", out, err)
	}
	for _, args := range [][]string{
		{},
		{"--state-dir", t.TempDir(), "--hostname", "x"},
		{"--state-dir", t.TempDir(), "--hostname", "x", "--caller-socket", "s", "--listen-port", "0"},
		{"--state-dir", t.TempDir(), "--hostname", "x", "--caller-socket", "s", "--listen-port", "70000"},
	} {
		var stdout, stderr bytes.Buffer
		command := exec.Command(bin, args...)
		command.Stdout, command.Stderr = &stdout, &stderr
		if code := exitCode(command.Run()); code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "are needed") {
			t.Fatalf("%v: exit %d, stdout %q, stderr %q (want 2, nothing on stdout, the reason on stderr)", args, code, stdout.String(), stderr.String())
		}
	}
	// A state folder that cannot be made: the program could not start.
	blocker := filepath.Join(t.TempDir(), "file")
	os.WriteFile(blocker, nil, 0o600)
	command := exec.Command(bin, "--state-dir", filepath.Join(blocker, "state"), "--hostname", "x", "--caller-socket", "s")
	command.Stdin = strings.NewReader("")
	if code := exitCode(command.Run()); code != 1 {
		t.Fatalf("a state folder that cannot be made: exit %d, want 1", code)
	}
}

// The release build has no upload to Tailscale's log service in it (README "Privacy"): logtail's uploader is not linked,
// as it is in a build without the tag. (The host name alone is no proof: Tailscale's TLS dialer compares a dialed host
// with it, and on amd64 that constant stays in the binary.)
func TestReleaseBuildHasNoLogUpload(t *testing.T) {
	bin := releaseBinary(t)
	info, err := buildinfo.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range strings.Split(releaseTags, ",") {
		tagged := false
		for _, setting := range info.Settings {
			if setting.Key == "-tags" && slices.Contains(strings.Split(setting.Value, ","), tag) {
				tagged = true
			}
		}
		if !tagged {
			t.Fatalf("the release build is made with -tags %s: %v", releaseTags, info.Settings)
		}
	}
	symbols, err := exec.Command("go", "tool", "nm", bin).Output()
	if err != nil {
		t.Fatalf("go tool nm: %v", err)
	}
	if !bytes.Contains(symbols, []byte("tailscale.com/tsnet.(*Server).Start")) {
		t.Fatal("the symbol table was not read (tsnet's Start is missing from it)")
	}
	for _, uploader := range []string{"tailscale.com/logtail.(*Logger).upload", "tailscale.com/logtail.(*Logger).uploading"} {
		for _, line := range strings.Split(string(symbols), "\n") {
			if strings.HasSuffix(strings.TrimSpace(line), " "+uploader) {
				t.Fatalf("the release build links Tailscale's log uploader: %s", line)
			}
		}
	}
}

type process struct {
	t       *testing.T
	command *exec.Cmd
	stdin   io.WriteCloser
	mu      sync.Mutex
	lines   []string
	stderr  bytes.Buffer
	replies map[string]chan map[string]any
	ready   chan struct{}
	exited  chan error
	next    int
}

func startProcess(t *testing.T, bin string, args []string, env []string) *process {
	t.Helper()
	p := &process{t: t, replies: map[string]chan map[string]any{}, ready: make(chan struct{}), exited: make(chan error, 1)}
	p.command = exec.Command(bin, args...)
	p.command.Env = env
	p.command.Stderr = &lockedWriter{mu: &p.mu, w: &p.stderr}
	p.stdin, _ = p.command.StdinPipe()
	stdout, _ := p.command.StdoutPipe()
	if err := p.command.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		scanner := bufio.NewScanner(stdout)
		first := true
		for scanner.Scan() {
			line := scanner.Text()
			p.mu.Lock()
			p.lines = append(p.lines, line)
			p.mu.Unlock()
			var message map[string]any
			if json.Unmarshal([]byte(line), &message) != nil {
				t.Errorf("stdout carries only JSON lines, not %q", line)
				continue
			}
			if first {
				first = false
				if message["event"] != "ready" {
					t.Errorf("the first line is the ready event, not %s", line)
				}
				close(p.ready)
			}
			if id, ok := message["id"].(string); ok {
				p.mu.Lock()
				reply := p.replies[id]
				delete(p.replies, id)
				p.mu.Unlock()
				if reply != nil {
					reply <- message
				}
			}
		}
		p.exited <- p.command.Wait()
	}()
	t.Cleanup(func() { p.command.Process.Kill() })
	select {
	case <-p.ready:
	case <-time.After(30 * time.Second):
		t.Fatal("the program did not get ready")
	}
	return p
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}

func (p *process) call(action string, input any) map[string]any {
	p.t.Helper()
	p.mu.Lock()
	p.next++
	id := fmt.Sprint(p.next)
	reply := make(chan map[string]any, 1)
	p.replies[id] = reply
	p.mu.Unlock()
	request := map[string]any{"id": id, "action": action}
	if input != nil {
		request["input"] = input
	}
	line, _ := json.Marshal(request)
	p.stdin.Write(append(line, '\n'))
	select {
	case answer := <-reply:
		return answer
	case <-time.After(60 * time.Second):
		p.t.Fatalf("no reply to %s", action)
		return nil
	}
}

func (p *process) state() string {
	p.t.Helper()
	result, _ := p.call("status", nil)["result"].(map[string]any)
	state, _ := result["state"].(string)
	return state
}

func (p *process) waitState(want string) {
	p.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for p.state() != want {
		if time.Now().After(deadline) {
			p.t.Fatalf("state %s, want %s", p.state(), want)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (p *process) waitExit(what string) {
	p.t.Helper()
	select {
	case err := <-p.exited:
		if code := exitCode(err); code != 0 {
			p.t.Fatalf("%s: exit %d, want 0 (%s)", what, code, p.output())
		}
	case <-time.After(25 * time.Second):
		p.t.Fatalf("%s: the program did not stop", what)
	}
}

func (p *process) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.lines, "\n") + "\n" + p.stderr.String()
}

func TestTheProcessAgainstTheTestNetwork(t *testing.T) {
	const key = "tskey-auth-kCMDTEST1-4444444444444444444444444444"
	bin := releaseBinary(t)
	control := &testcontrol.Server{
		DERPMap:        integration.RunDERPAndSTUN(t, logger.Discard, "127.0.0.1"),
		DNSConfig:      &tailcfg.DNSConfig{Proxied: true},
		MagicDNSDomain: "tail-scale.ts.net",
		RequireAuthKey: key,
	}
	control.HTTPTestServer = httptest.NewUnstartedServer(control)
	control.HTTPTestServer.Start()
	t.Cleanup(control.HTTPTestServer.Close)

	callerSocket := filepath.Join(t.TempDir(), "caller.sock")
	if runtime.GOOS == "windows" {
		callerSocket = `\\.\pipe\abn-cmd-test-none`
	}
	args := []string{"--state-dir", filepath.Join(t.TempDir(), "state"), "--hostname", "abx-cmd-test", "--caller-socket", callerSocket,
		"--control-url", control.HTTPTestServer.URL, "--verbose"}
	// The environment holds the network's key under both names: the program must not take it.
	env := append(os.Environ(), "TS_AUTHKEY="+key, "TS_AUTH_KEY="+key)

	first := startProcess(t, bin, args, env)
	time.Sleep(5 * time.Second)
	if state := first.state(); state != "notJoined" || len(control.AllNodes()) != 0 {
		t.Fatalf("with a key in the environment: %s, %d machines registered (want notJoined, none)", state, len(control.AllNodes()))
	}
	if answer := first.call("useAuthKey", map[string]string{"key": key}); answer["ok"] != true {
		t.Fatalf("useAuthKey: %v", answer)
	}
	first.waitState("joined")
	// REQ-014 (PC-F1): joined, the program listens on no network interface of the computer; only on loopback (its
	// relay). Watched for a while, since the network library opens its listeners as the network map arrives.
	var listened []string
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		addresses, err := listeningAddresses(first.command.Process.Pid)
		if err != nil {
			t.Fatalf("listing the program's sockets: %v", err)
		}
		listened = addresses
		for _, address := range addresses {
			if !isLoopback(address) {
				t.Fatalf("joined, the program listens on %s, beyond loopback (all its listeners: %v)", address, addresses)
			}
		}
	}
	if len(listened) == 0 {
		t.Fatal("the program's sockets were not read: not even its relay on 127.0.0.1 was listed")
	}
	first.stdin.Close()
	first.waitExit("stdin closed")
	if strings.Contains(first.output(), "kCMDTEST1") {
		t.Fatal("the auth key appears in the program's output or its verbose log")
	}

	// A restart rejoins by itself; SIGTERM stops it (exit 0).
	second := startProcess(t, bin, args, env)
	second.waitState("joined")
	if runtime.GOOS == "windows" {
		second.stdin.Close()
		second.waitExit("stdin closed")
		return
	}
	second.command.Process.Signal(syscall.SIGTERM)
	second.waitExit("SIGTERM")
}

package main

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// FU-661-06: a build without -tags ts_omit_logtail could upload logs to Tailscale, so it refuses to start, even for
// --version; the README's "nothing is uploaded" then holds for every build that runs.
func TestABuildWithLogUploadRefusesToStart(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "with-log-upload")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, "--version").CombinedOutput()
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 1 || !strings.Contains(string(out), "build with -tags ts_omit_logtail") {
		t.Fatalf("an untagged build must refuse: %v %q", err, out)
	}
}

// PC-F1 (REQ-014): a build with Tailscale's peer API server in it would listen on every network interface of the
// computer in userspace mode, so it refuses to start, even for --version.
func TestABuildWithThePeerAPIServerRefusesToStart(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "with-peerapi-server")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-tags", "ts_omit_logtail", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, "--version").CombinedOutput()
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 1 || !strings.Contains(string(out), "build with -tags ts_omit_logtail,ts_omit_peerapiserver") {
		t.Fatalf("a build with the peer API server must refuse: %v %q", err, out)
	}
}

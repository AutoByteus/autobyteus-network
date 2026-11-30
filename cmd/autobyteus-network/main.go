// Command autobyteus-network is the AutoByteus Network program: it keeps one AutoByteus node's membership of a
// private network (Tailscale, userspace: the computer's own Tailscale app is never touched), hands each connection
// that arrives on the node's private address to the node with the caller the network proved, and relays the node's
// and the desktop's connections to private addresses. Its server part talks to it in JSON lines on stdin/stdout
// (internal/control); closing stdin stops it.
//
// Usage:
//
//	autobyteus-network --state-dir <dir> --hostname <name> --caller-socket <path> [--listen-port 8000] [--control-url <url>] [--verbose]
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/AutoByteus/autobyteus-network/internal/program"
)

// version is set at build time (-ldflags "-X main.version=…").
var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	stateDir := flag.String("state-dir", "", "the folder that holds this machine's membership")
	hostname := flag.String("hostname", "", "this machine's name on the private network")
	callerSocket := flag.String("caller-socket", "", "the AutoByteus node's caller socket (Unix socket or named pipe)")
	listenPort := flag.Int("listen-port", program.ListenPort, "the port on this machine's private address")
	controlURL := flag.String("control-url", "", "the coordination server (empty: Tailscale's)")
	verbose := flag.Bool("verbose", false, "write the network library's verbose log to stderr")
	showVersion := flag.Bool("version", false, "print the version and stop")
	flag.Parse()
	logger := log.New(os.Stderr, "autobyteus-network: ", log.LstdFlags)
	if logUploadBuilt {
		logger.Print("this build could upload logs to Tailscale; build with -tags ts_omit_logtail")
		return 1
	}
	if *showVersion {
		fmt.Println(version)
		return 0
	}
	if *stateDir == "" || *hostname == "" || *callerSocket == "" || *listenPort < 1 || *listenPort > 65535 {
		logger.Print("--state-dir, --hostname and --caller-socket are needed")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	config := program.Config{StateDir: *stateDir, Hostname: *hostname, CallerSocket: *callerSocket, ListenPort: *listenPort,
		ControlURL: *controlURL, Version: version, Logf: logger.Printf}
	if *verbose {
		config.VerboseLogf = logger.Printf
	}
	if err := program.Run(ctx, config, os.Stdin, os.Stdout); err != nil {
		logger.Print(err)
		return 1
	}
	return 0
}

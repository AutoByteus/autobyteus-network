// Package program is the AutoByteus Tailscale program put together: the membership, the hand-over on the private
// address, the relay, and the JSON-lines channel to the server part. cmd/autobyteus-tailscale only reads flags.
package program

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"

	"github.com/AutoByteus/autobyteus-tailscale/internal/callersocket"
	"github.com/AutoByteus/autobyteus-tailscale/internal/control"
	"github.com/AutoByteus/autobyteus-tailscale/internal/handover"
	"github.com/AutoByteus/autobyteus-tailscale/internal/membership"
	"github.com/AutoByteus/autobyteus-tailscale/internal/relay"
)

// ListenPort is the port the program listens on at this machine's private address (design DS-2; a node's private
// address is http://<ip>:8000).
const ListenPort = 8000

// Config is one run of the program.
type Config struct {
	StateDir     string
	Hostname     string
	CallerSocket string
	ListenPort   int
	ControlURL   string
	Version      string
	// Logf is the program's own log (stderr); VerboseLogf, when set, also gets the network library's log.
	Logf        func(string, ...any)
	VerboseLogf func(string, ...any)
}

// Run runs the program until stdin ends or ctx is cancelled.
func Run(ctx context.Context, config Config, stdin io.Reader, stdout io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if config.ListenPort == 0 {
		config.ListenPort = ListenPort
	}
	network, err := membership.Open(membership.Options{StateDir: config.StateDir, Hostname: config.Hostname, ControlURL: config.ControlURL, Logf: config.VerboseLogf})
	if err != nil {
		return err
	}
	defer network.Close()

	credential, err := relay.NewCredential()
	if err != nil {
		return err
	}
	networkRelay := relay.New(credential, network.Dial, config.Logf)
	if err := networkRelay.Listen(); err != nil {
		return fmt.Errorf("the relay could not start: %w", err)
	}
	defer networkRelay.Close()

	listener, err := network.Listen(config.ListenPort)
	if err != nil {
		return fmt.Errorf("the private address could not be listened on: %w", err)
	}
	defer listener.Close()
	go func() {
		dial := func(ctx context.Context) (net.Conn, error) { return callersocket.Dial(ctx, config.CallerSocket) }
		if err := handover.Serve(ctx, listener, network.WhoIs, dial, config.Logf); err != nil {
			config.Logf("hand-over stopped: %v", err)
		}
	}()

	channel := control.NewChannel(stdout)
	go network.Watch(ctx, func(kind string) { channel.Event(kind, nil) })
	channel.Event("ready", map[string]any{"version": config.Version})

	handle := func(ctx context.Context, action string, input json.RawMessage) (any, error) {
		switch action {
		case "status":
			return network.Status(ctx)
		case "machines":
			return network.Machines(ctx)
		case "relay":
			return map[string]any{"port": networkRelay.Port(), "credential": networkRelay.Credential()}, nil
		case "signIn":
			url, err := network.SignIn(ctx)
			if err != nil {
				return nil, err
			}
			return map[string]any{"loginUrl": url}, nil
		case "useAuthKey":
			var body struct {
				Key string `json:"key"`
			}
			if len(input) == 0 || json.Unmarshal(input, &body) != nil {
				return nil, control.Fail("AUTH_KEY_INVALID", "That is not an auth key.")
			}
			if err := network.UseAuthKey(ctx, body.Key); err != nil {
				return nil, err
			}
			return network.Status(ctx)
		case "leave":
			if err := network.Leave(ctx); err != nil {
				return nil, err
			}
			return network.Status(ctx)
		case "version":
			return map[string]any{"version": config.Version}, nil
		default:
			return nil, control.Fail("UNKNOWN_ACTION", fmt.Sprintf("%q is not an action of this program", action))
		}
	}

	served := make(chan error, 1)
	go func() { served <- control.Serve(ctx, stdin, channel, handle) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
		return nil
	}
}

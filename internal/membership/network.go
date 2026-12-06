// Package membership is this machine's membership of the private network: a userspace Tailscale node (tsnet) with
// its own state folder. It never touches the computer's own Tailscale app.
package membership

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
	"tailscale.com/types/views"

	"github.com/AutoByteus/autobyteus-tailscale/internal/control"
	"github.com/AutoByteus/autobyteus-tailscale/internal/handover"
)

// SignInTimeout bounds waiting for the network's sign-in link.
const SignInTimeout = 30 * time.Second

// AuthKeyTimeout bounds waiting for the network to take an auth key.
const AuthKeyTimeout = 30 * time.Second

// StaleLoginErrorWindow is how long after an auth key is given the login errors of earlier attempts may still arrive.
const StaleLoginErrorWindow = time.Second

// Options configure one membership.
type Options struct {
	// StateDir holds the membership (Tailscale's state in StateDir/tailscale, and membership.json).
	StateDir string
	// Hostname is this machine's name on the network.
	Hostname string
	// ControlURL is the coordination server; empty means Tailscale's.
	ControlURL string
	// Logf receives the network library's verbose log; nil discards it. Sign-in links and keys never reach it.
	Logf func(string, ...any)
	// Now is the clock (tests); time.Now by default.
	Now func() time.Time
}

// MachineInfo is this machine as the network knows it.
type MachineInfo struct {
	Name    string  `json:"name"`
	IP      string  `json:"ip"`
	ID      string  `json:"id"`
	Account *string `json:"account"`
}

// Status is the reply to `status`.
type Status struct {
	State   State        `json:"state"`
	Machine *MachineInfo `json:"machine,omitempty"`
	Message string       `json:"message"`
}

// Machine is one other machine of the network (reply to `machines`).
type Machine struct {
	Name     string  `json:"name"`
	IP       string  `json:"ip"`
	ID       string  `json:"id"`
	Account  *string `json:"account"`
	SharedBy *string `json:"sharedBy,omitempty"`
	Online   bool    `json:"online"`
}

// Network is a running membership.
type Network struct {
	opts   Options
	server *tsnet.Server
	client *local.Client

	mu              sync.Mutex
	connectingSince time.Time
	lastBackend     string
}

func (n *Network) now() time.Time {
	if n.opts.Now != nil {
		return n.opts.Now()
	}
	return time.Now()
}

// Open starts the membership with the state it has (a machine that joined before rejoins by itself). Only an auth
// key given to UseAuthKey is ever used: TS_AUTHKEY and TS_AUTH_KEY from the environment are cleared.
func Open(opts Options) (*Network, error) {
	if opts.StateDir == "" || opts.Hostname == "" {
		return nil, errors.New("a state folder and a hostname are needed")
	}
	tailscaleDir := filepath.Join(opts.StateDir, "tailscale")
	if err := os.MkdirAll(tailscaleDir, 0o700); err != nil {
		return nil, err
	}
	os.Unsetenv("TS_AUTHKEY")
	os.Unsetenv("TS_AUTH_KEY")
	server := &tsnet.Server{
		Dir:        tailscaleDir,
		Hostname:   opts.Hostname,
		ControlURL: opts.ControlURL,
		// The sign-in link goes only to `signIn`'s caller, never to a log.
		UserLogf: func(string, ...any) {},
		Logf:     opts.Logf,
	}
	if err := server.Start(); err != nil {
		return nil, fmt.Errorf("the network could not start: %w", err)
	}
	client, err := server.LocalClient()
	if err != nil {
		server.Close()
		return nil, err
	}
	n := &Network{opts: opts, server: server, client: client}
	n.connectingSince = n.now()
	return n, nil
}

// Close leaves the network running state (not the membership: the next start rejoins).
func (n *Network) Close() error { return n.server.Close() }

// Listen opens a listener on this machine's private address.
func (n *Network) Listen(port int) (net.Listener, error) {
	return n.server.Listen("tcp", fmt.Sprintf(":%d", port))
}

// Dial opens a connection to an address of the network.
func (n *Network) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	return n.server.Dial(ctx, network, address)
}

func accountOf(users map[tailcfg.UserID]tailcfg.UserProfile, id tailcfg.UserID, tagged bool) *string {
	if tagged || id.IsZero() {
		return nil
	}
	profile, ok := users[id]
	if !ok || profile.LoginName == "" {
		return nil
	}
	login := profile.LoginName
	return &login
}

func firstIPv4(addrs []netip.Addr) string {
	for _, addr := range addrs {
		if addr.Is4() {
			return addr.String()
		}
	}
	return ""
}

// tagged says whether a machine carries tags (a tagged machine belongs to no account).
func tagged(tags *views.Slice[string]) bool { return tags != nil && tags.Len() > 0 }

// noteBackend keeps when the backend started connecting (for `unreachable`).
func (n *Network) noteBackend(backend string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	connecting := backend == "NoState" || backend == "Starting"
	wasConnecting := n.lastBackend == "" || n.lastBackend == "NoState" || n.lastBackend == "Starting"
	if connecting && !wasConnecting {
		n.connectingSince = n.now()
	}
	n.lastBackend = backend
}

// Status is the membership's state now, with this machine while the network knows it.
func (n *Network) Status(ctx context.Context) (Status, error) {
	st, err := n.client.StatusWithoutPeers(ctx)
	if err != nil {
		return Status{}, err
	}
	n.noteBackend(st.BackendState)
	remembered := readMemory(n.opts.StateDir)
	var keyExpiry *time.Time
	var machine *MachineInfo
	if st.Self != nil {
		// The network's expiry of this machine's key, in every state: an expired key ends Running.
		keyExpiry = st.Self.KeyExpiry
	}
	if self := st.Self; self != nil && st.BackendState == "Running" {
		if ip := firstIPv4(self.TailscaleIPs); ip != "" && self.ID != "" {
			machine = &MachineInfo{Name: self.HostName, IP: ip, ID: string(self.ID), Account: accountOf(st.User, self.UserID, tagged(self.Tags))}
		}
		if !remembered.Joined || !sameTime(remembered.KeyExpiry, keyExpiry) {
			remembered = memory{Joined: true, KeyExpiry: keyExpiry}
			_ = writeMemory(n.opts.StateDir, remembered)
		}
	}
	n.mu.Lock()
	since := n.connectingSince
	n.mu.Unlock()
	state, message := stateOf(stateInput{backend: st.BackendState, keyExpiry: keyExpiry, remembered: remembered, now: n.now(), connectingSince: since})
	if state != Joined {
		machine = nil
	}
	return Status{State: state, Machine: machine, Message: message}, nil
}

// rememberKeyExpiry keeps the network's latest expiry of this machine's key while it is a member.
func (n *Network) rememberKeyExpiry(expiry time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	remembered := readMemory(n.opts.StateDir)
	if remembered.Joined && !sameTime(remembered.KeyExpiry, &expiry) {
		remembered.KeyExpiry = &expiry
		_ = writeMemory(n.opts.StateDir, remembered)
	}
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// Machines is every other machine of the network: name, private IPv4 address, stable ID, the account that added it
// (none for a tagged machine), who shared it into this network when it is shared, and whether it is online.
func (n *Network) Machines(ctx context.Context) ([]Machine, error) {
	st, err := n.client.Status(ctx)
	if err != nil {
		return nil, err
	}
	return machinesFrom(st), nil
}

// tailnetSuffixOf is the DNS suffix of this machine's own tailnet (tail0347f8.ts.net), lower case.
func tailnetSuffixOf(st *ipnstate.Status) string {
	if st.CurrentTailnet != nil && st.CurrentTailnet.MagicDNSSuffix != "" {
		return strings.ToLower(st.CurrentTailnet.MagicDNSSuffix)
	}
	return strings.ToLower(st.MagicDNSSuffix) // the legacy field, when CurrentTailnet is absent
}

// sharedIn says whether a machine was shared into this tailnet from another one. Tailscale marks such a machine by no
// flag (ShareeNode and AltSharerUserID are empty: PoC 2a, 2026-11-30); it keeps its home tailnet's DNS name, so a name
// outside this tailnet's suffix is the mark.
func sharedIn(peer *ipnstate.PeerStatus, ownSuffix string) bool {
	name := strings.TrimSuffix(strings.ToLower(peer.DNSName), ".")
	return ownSuffix != "" && name != "" && !strings.HasSuffix(name, "."+ownSuffix)
}

// machinesFrom reads the machine list from a status: nothing unless joined; not the machines shown only because they
// may connect to a shared machine (ShareeNode); not a machine without a private IPv4 address. A machine shared into
// this tailnet is `sharedBy` its sharer (when Tailscale names one) or else its owner's account.
func machinesFrom(st *ipnstate.Status) []Machine {
	machines := []Machine{}
	if st == nil || st.BackendState != "Running" {
		return machines
	}
	ownSuffix := tailnetSuffixOf(st)
	for _, peer := range st.Peer {
		if peer == nil || peer.ShareeNode {
			continue
		}
		ip := firstIPv4(peer.TailscaleIPs)
		if ip == "" || peer.ID == "" {
			continue
		}
		machine := Machine{Name: peer.HostName, IP: ip, ID: string(peer.ID), Account: accountOf(st.User, peer.UserID, tagged(peer.Tags)), Online: peer.Online}
		if !peer.AltSharerUserID.IsZero() {
			machine.SharedBy = accountOf(st.User, peer.AltSharerUserID, false)
		} else if sharedIn(peer, ownSuffix) {
			machine.SharedBy = machine.Account
		}
		machines = append(machines, machine)
	}
	sort.Slice(machines, func(i, j int) bool { return machines[i].Name+machines[i].ID < machines[j].Name+machines[j].ID })
	return machines
}

// WhoIs names the caller of a connection that arrived on this machine's private address.
func (n *Network) WhoIs(ctx context.Context, remoteAddr string) (handover.Caller, error) {
	who, err := n.client.WhoIs(ctx, remoteAddr)
	if err != nil {
		return handover.Caller{}, err
	}
	if who == nil || who.Node == nil || who.Node.StableID == "" {
		return handover.Caller{}, errors.New("the network does not know this caller")
	}
	addrPort, err := netip.ParseAddrPort(remoteAddr)
	if err != nil {
		return handover.Caller{}, err
	}
	var account *string
	if !who.Node.IsTagged() && who.UserProfile != nil && who.UserProfile.LoginName != "" {
		login := who.UserProfile.LoginName
		account = &login
	}
	return handover.Caller{Machine: string(who.Node.StableID), Account: account, IP: addrPort.Addr().Unmap().String()}, nil
}

// joinPrefs are the preferences tsnet's own Start gives (this machine's name, running, the coordination server as tsnet
// chooses it). A join action's Start gives them again: after Leave, the new login profile would otherwise use
// Tailscale's own coordination server, whatever this program was started with (CR-T2-002).
func (n *Network) joinPrefs() *ipn.Prefs {
	prefs := ipn.NewPrefs()
	prefs.Hostname = n.opts.Hostname
	prefs.WantRunning = true
	prefs.ControlURL = n.opts.ControlURL
	if prefs.ControlURL == "" {
		prefs.ControlURL = os.Getenv("TS_CONTROL_URL")
	}
	return prefs
}

// alreadyJoined refuses a join action while this machine is a member (isMember): joined, or reconnecting.
var alreadyJoined = control.Fail("ALREADY_JOINED", "This machine is already on the private network.")

// SignIn returns the network's sign-in link for this machine (the person opens it in a browser). It refuses while this
// machine is a member, also while it reconnects after a restart (isMember). A link still open is given again; otherwise
// the login starts on a new control client without an auth key: a key an earlier useAuthKey gave (refused, timed out
// or abandoned) never outlives it (CR-T2-002; tsnet's Start keeps a key in its control client until the next Start).
func (n *Network) SignIn(ctx context.Context) (string, error) {
	st, err := n.client.StatusWithoutPeers(ctx)
	if err != nil {
		return "", err
	}
	if isMember(st.BackendState, readMemory(n.opts.StateDir)) {
		return "", alreadyJoined
	}
	if st.AuthURL == "" {
		if err := n.client.Start(ctx, ipn.Options{UpdatePrefs: n.joinPrefs()}); err != nil {
			return "", err
		}
		if err := n.client.StartLoginInteractive(ctx); err != nil {
			return "", err
		}
	}
	deadline := time.Now().Add(SignInTimeout)
	for {
		st, err := n.client.StatusWithoutPeers(ctx)
		if err != nil {
			return "", err
		}
		if st.AuthURL != "" {
			return st.AuthURL, nil
		}
		if st.BackendState == "Running" {
			return "", alreadyJoined
		}
		if time.Now().After(deadline) {
			return "", control.Fail("NO_SIGN_IN_LINK", "The network gave no sign-in link in time. Try again.")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// ValidAuthKey says whether a text can be an auth key (it is never logged or echoed).
func ValidAuthKey(key string) bool {
	return len(key) >= 8 && len(key) <= 512 && !strings.ContainsAny(key, " \t\r\n")
}

// UseAuthKey joins with an auth key the person made at the network's admin console. It returns when the network
// took the key (joined, or waiting for an administrator's approval), or refuses at once when the network says so.
func (n *Network) UseAuthKey(ctx context.Context, key string) error {
	if !ValidAuthKey(key) {
		return control.Fail("AUTH_KEY_INVALID", "That is not an auth key.")
	}
	st, err := n.client.StatusWithoutPeers(ctx)
	if err != nil {
		return err
	}
	if isMember(st.BackendState, readMemory(n.opts.StateDir)) {
		return alreadyJoined
	}
	ctx, cancel := context.WithTimeout(ctx, AuthKeyTimeout)
	defer cancel()
	watcher, err := n.client.WatchIPNBus(ctx, 0)
	if err != nil {
		return err
	}
	defer watcher.Close()
	refused := control.Fail("AUTH_KEY_REFUSED", "The network did not take this key: it may be used, expired or for another network.")
	// Start gives the key to a new control client, which sends it at every registration until the next Start (SignIn
	// starts one without a key); the login itself is started explicitly.
	if err := n.client.Start(ctx, ipn.Options{UpdatePrefs: n.joinPrefs(), AuthKey: key}); err != nil {
		return refused
	}
	if err := n.client.StartLoginInteractive(ctx); err != nil {
		return refused
	}
	started := time.Now()
	for {
		notify, err := watcher.Next()
		if err != nil {
			return refused
		}
		// Errors of earlier login attempts are passed on right after Start; only an error later than that, with
		// no progress, is the network's answer to this key (it then repeats it at every retry).
		if notify.ErrMessage != nil && time.Since(started) >= StaleLoginErrorWindow {
			return refused
		}
		if notify.State != nil && (*notify.State == ipn.Running || *notify.State == ipn.NeedsMachineAuth) {
			return nil
		}
	}
}

// Leave signs this machine out of the network and forgets that it was joined.
func (n *Network) Leave(ctx context.Context) error {
	if err := n.client.Logout(ctx); err != nil {
		return err
	}
	return forgetMemory(n.opts.StateDir)
}

// Watch reports changes until ctx ends: "status" when the membership's state may have changed, "machines" when the
// machine list may have changed.
func (n *Network) Watch(ctx context.Context, changed func(kind string)) {
	for ctx.Err() == nil {
		watcher, err := n.client.WatchIPNBus(ctx, ipn.NotifyInitialState|ipn.NotifyPeerChanges)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
				continue
			}
		}
		for {
			notify, err := watcher.Next()
			if err != nil {
				break
			}
			if notify.State != nil || notify.SelfChange != nil {
				if notify.State != nil {
					n.noteBackend(notify.State.String())
				}
				if self := notify.SelfChange; self != nil && self.KeyExpiry.After(time.Time{}) {
					n.rememberKeyExpiry(self.KeyExpiry)
				}
				changed("status")
			}
			if len(notify.PeersChanged) > 0 || len(notify.PeersRemoved) > 0 || len(notify.PeerChangedPatch) > 0 {
				changed("machines")
			}
		}
		watcher.Close()
	}
}

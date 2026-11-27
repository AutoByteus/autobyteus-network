package membership

import (
	"net/netip"
	"testing"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

func TestMachinesFrom(t *testing.T) {
	tags := views.SliceOf([]string{"tag:server"})
	peer := func(id, host, ip string, user tailcfg.UserID) *ipnstate.PeerStatus {
		return &ipnstate.PeerStatus{ID: tailcfg.StableNodeID(id), HostName: host, TailscaleIPs: []netip.Addr{netip.MustParseAddr(ip), netip.MustParseAddr("fd7a:115c:a1e0::1")}, UserID: user, Online: true}
	}
	shared := peer("n-shared", "carol-nas", "100.88.80.82", 3)
	shared.AltSharerUserID = 3
	offline := peer("n-off", "old-laptop", "100.88.80.83", 1)
	offline.Online = false
	taggedPeer := peer("n-tagged", "build-box", "100.88.80.84", 9)
	taggedPeer.Tags = &tags
	sharee := peer("n-sharee", "someone-elses", "100.88.80.85", 4)
	sharee.ShareeNode = true
	noIPv4 := &ipnstate.PeerStatus{ID: "n-v6", HostName: "v6-only", TailscaleIPs: []netip.Addr{netip.MustParseAddr("fd7a:115c:a1e0::9")}, UserID: 1}
	st := &ipnstate.Status{
		BackendState: "Running",
		User: map[tailcfg.UserID]tailcfg.UserProfile{
			1: {LoginName: "ryan@example.com"}, 2: {LoginName: "bob@example.com"}, 3: {LoginName: "carol@example.com"}, 9: {LoginName: "tagged-devices"},
		},
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): peer("n-linux", "linux-box", "100.88.80.80", 1),
			key.NewNode().Public(): peer("n-bob", "bob-laptop", "100.88.80.81", 2),
			key.NewNode().Public(): shared,
			key.NewNode().Public(): offline,
			key.NewNode().Public(): taggedPeer,
			key.NewNode().Public(): sharee,
			key.NewNode().Public(): noIPv4,
		},
	}
	got := machinesFrom(st)
	text := func(s *string) string {
		if s == nil {
			return "<none>"
		}
		return *s
	}
	var lines []string
	for _, m := range got {
		lines = append(lines, m.Name+" "+m.IP+" "+m.ID+" "+text(m.Account)+" shared:"+text(m.SharedBy)+" "+map[bool]string{true: "online", false: "offline"}[m.Online])
	}
	want := []string{
		"bob-laptop 100.88.80.81 n-bob bob@example.com shared:<none> online",
		"build-box 100.88.80.84 n-tagged <none> shared:<none> online",
		"carol-nas 100.88.80.82 n-shared carol@example.com shared:carol@example.com online",
		"linux-box 100.88.80.80 n-linux ryan@example.com shared:<none> online",
		"old-laptop 100.88.80.83 n-off ryan@example.com shared:<none> offline",
	}
	if len(lines) != len(want) {
		t.Fatalf("%v", lines)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Errorf("%d: %s\n   want %s", i, lines[i], want[i])
		}
	}
	if len(machinesFrom(&ipnstate.Status{BackendState: "NeedsLogin", Peer: st.Peer})) != 0 {
		t.Fatal("no machines unless joined")
	}
}

package membership

import (
	"net/netip"
	"strings"
	"testing"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

func TestMachinesFrom(t *testing.T) {
	tags := views.SliceOf([]string{"tag:server"})
	peer := func(id, host, ip string, user tailcfg.UserID) *ipnstate.PeerStatus {
		return &ipnstate.PeerStatus{ID: tailcfg.StableNodeID(id), HostName: host, DNSName: strings.ToLower(host) + ".tail0347f8.ts.net.",
			TailscaleIPs: []netip.Addr{netip.MustParseAddr(ip), netip.MustParseAddr("fd7a:115c:a1e0::1")}, UserID: user, Online: true}
	}
	// Shared in from another tailnet, as Tailscale reports it (PoC 2a, 2026-11-30): no ShareeNode, no
	// AltSharerUserID, the owner as UserID, and its home tailnet's DNS name.
	sharedInByName := peer("n-normymac", "NormyMac", "100.65.37.54", 5)
	sharedInByName.DNSName = "normymac.tail8d40f7.ts.net."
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
			1: {LoginName: "ryan@example.com"}, 2: {LoginName: "bob@example.com"}, 3: {LoginName: "carol@example.com"}, 5: {LoginName: "normywq@example.com"},
			9: {LoginName: "tagged-devices"},
		},
		CurrentTailnet: &ipnstate.TailnetStatus{MagicDNSSuffix: "tail0347f8.ts.net"},
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): peer("n-linux", "linux-box", "100.88.80.80", 1),
			key.NewNode().Public(): peer("n-bob", "bob-laptop", "100.88.80.81", 2),
			key.NewNode().Public(): shared,
			key.NewNode().Public(): offline,
			key.NewNode().Public(): taggedPeer,
			key.NewNode().Public(): sharee,
			key.NewNode().Public(): noIPv4,
			key.NewNode().Public(): sharedInByName,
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
		"NormyMac 100.65.37.54 n-normymac normywq@example.com shared:normywq@example.com online",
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

func TestSharedInNeedsAnotherTailnetsName(t *testing.T) {
	own := "tail0347f8.ts.net"
	for name, want := range map[string]bool{
		"normymac.tail8d40f7.ts.net.": true, "abx-test-mac.tail0347f8.ts.net.": false, "ABX-TEST-MAC.TAIL0347F8.TS.NET": false,
		"": false, "x.nottail0347f8.ts.net.": true,
	} {
		if got := sharedIn(&ipnstate.PeerStatus{DNSName: name}, own); got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
	if sharedIn(&ipnstate.PeerStatus{DNSName: "normymac.tail8d40f7.ts.net."}, "") {
		t.Error("without this tailnet's suffix nothing is read as shared")
	}
	if tailnetSuffixOf(&ipnstate.Status{MagicDNSSuffix: "Tail0347F8.ts.net"}) != own {
		t.Error("the legacy suffix field, lower case")
	}
}

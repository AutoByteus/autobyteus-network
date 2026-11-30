package membership

import (
	"path/filepath"
	"testing"
	"time"
)

func TestStateOf(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Minute), now.Add(24*time.Hour)
	joined := memory{Joined: true, KeyExpiry: &future}
	for _, c := range []struct {
		name string
		in   stateInput
		want State
	}{
		{"running", stateInput{backend: "Running", keyExpiry: &future}, Joined},
		{"running without expiry (disabled)", stateInput{backend: "Running"}, Joined},
		{"running with an expired key", stateInput{backend: "Running", keyExpiry: &past}, Expired},
		{"approval", stateInput{backend: "NeedsMachineAuth"}, WaitingApproval},
		{"never joined", stateInput{backend: "NeedsLogin"}, NotJoined},
		{"left (Stopped, no memory)", stateInput{backend: "Stopped"}, NotJoined},
		{"signed out after joining", stateInput{backend: "NeedsLogin", remembered: joined}, SignedOut},
		{"expired after joining", stateInput{backend: "NeedsLogin", remembered: memory{Joined: true, KeyExpiry: &past}}, Expired},
		{"expired: the network says so as Running ends", stateInput{backend: "NeedsLogin", keyExpiry: &past, remembered: joined}, Expired},
		{"starting, joined before", stateInput{backend: "Starting", remembered: joined, connectingSince: now.Add(-5 * time.Second)}, Joined},
		{"starting, never joined", stateInput{backend: "NoState", connectingSince: now}, NotJoined},
		{"connecting too long", stateInput{backend: "Starting", remembered: joined, connectingSince: now.Add(-ConnectingGrace)}, Unreachable},
	} {
		c.in.now = now
		if c.in.connectingSince.IsZero() {
			c.in.connectingSince = now
		}
		if got, message := stateOf(c.in); got != c.want || message == "" {
			t.Errorf("%s: %s (%q), want %s", c.name, got, message, c.want)
		}
	}
}

func TestMemory(t *testing.T) {
	dir := t.TempDir()
	if readMemory(dir).Joined {
		t.Fatal("nothing remembered at first")
	}
	expiry := time.Date(2027, 5, 1, 0, 0, 0, 0, time.UTC)
	if err := writeMemory(dir, memory{Joined: true, KeyExpiry: &expiry}); err != nil {
		t.Fatal(err)
	}
	if got := readMemory(dir); !got.Joined || !got.KeyExpiry.Equal(expiry) {
		t.Fatalf("remembered: %+v", got)
	}
	if err := forgetMemory(dir); err != nil || readMemory(dir).Joined {
		t.Fatal("forgotten")
	}
	if err := forgetMemory(filepath.Join(dir, "none")); err != nil {
		t.Fatal(err)
	}
}

func TestValidAuthKey(t *testing.T) {
	for key, want := range map[string]bool{"tskey-auth-k123-abcdef": true, "short": false, "with space key": false, "": false} {
		if ValidAuthKey(key) != want {
			t.Errorf("%q", key)
		}
	}
}

// CR-T2-001: one rule for "a member", the one `status` reads joined from, and the join actions refuse while it holds.
func TestIsMember(t *testing.T) {
	joined := memory{Joined: true}
	for _, c := range []struct {
		name       string
		backend    string
		remembered memory
		want       bool
	}{
		{"running", "Running", memory{}, true},
		{"starting after a restart, joined before (status: joined, Connecting…)", "Starting", joined, true},
		{"no state yet after a restart, joined before (also once it reads unreachable after the grace)", "NoState", joined, true},
		{"starting, never joined", "Starting", memory{}, false},
		{"not joined", "NeedsLogin", memory{}, false},
		{"signed out or expired after joining", "NeedsLogin", joined, false},
		{"left", "Stopped", joined, false},
		{"waiting for approval", "NeedsMachineAuth", joined, false},
	} {
		if got := isMember(c.backend, c.remembered); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// The rule and the state agree: every member reading is joined or (after the grace) unreachable.
	now := time.Now()
	for _, backend := range []string{"NoState", "Starting"} {
		for _, since := range []time.Time{now, now.Add(-ConnectingGrace)} {
			state, _ := stateOf(stateInput{backend: backend, remembered: joined, now: now, connectingSince: since})
			if state != Joined && state != Unreachable {
				t.Errorf("%s since %v: %s", backend, now.Sub(since), state)
			}
		}
	}
}

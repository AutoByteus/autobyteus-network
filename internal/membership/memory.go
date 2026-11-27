package membership

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// memory is what the program keeps about its own membership, besides Tailscale's state: whether this machine was
// joined (so a sign-out reads as signedOut, not notJoined) and its key expiry then (so an expiry reads as expired).
type memory struct {
	Joined    bool       `json:"joined"`
	KeyExpiry *time.Time `json:"keyExpiry,omitempty"`
}

const memoryFile = "membership.json"

func readMemory(dir string) memory {
	var m memory
	data, err := os.ReadFile(filepath.Join(dir, memoryFile))
	if err != nil {
		return memory{}
	}
	if json.Unmarshal(data, &m) != nil {
		return memory{}
	}
	return m
}

func writeMemory(dir string, m memory) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	file := filepath.Join(dir, memoryFile)
	temp := file + ".tmp"
	if err := os.WriteFile(temp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temp, file)
}

func forgetMemory(dir string) error {
	err := os.Remove(filepath.Join(dir, memoryFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

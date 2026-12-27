package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"landremote/internal/rendezvous"
)

func migrationFixture(t *testing.T, id string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "migration-corpus", "signal", id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func migrationPeer(id, role string) rendezvous.PeerRecord {
	return rendezvous.PeerRecord{DeviceID: strings.Repeat(id, 64), Role: role, Revoked: new(bool)}
}

// These are the V1 decisions in direct_signal.go, including the implicit
// controller listener and the first configured, required WSS fallback.
func TestV1EffectiveBaseline(t *testing.T) {
	peer := migrationPeer("a", rendezvous.RoleController)
	for _, tc := range []struct {
		id, selected, fallback string
		port                   int
	}{
		{"RT-T01", "implicit", "primary", 4443},
		{"RT-T02", "primary", "secondary", 4445},
		{"RT-T03", "primary", "primary", 0},
	} {
		t.Run(tc.id, func(t *testing.T) {
			raw := migrationFixture(t, tc.id)
			cfg, err := rendezvous.DecodeProfileV1(raw)
			if err != nil {
				t.Fatal(err)
			}
			chosen := peerProfile(cfg, peer.DeviceID)
			fallback, required := runtimeProfiles(cfg)
			if chosen.ID != tc.selected || fallback != tc.fallback || !required[tc.fallback] || required["historical"] {
				t.Fatal("V1 selection changed")
			}
			before, err := ComputeEffectiveV1(raw, []rendezvous.PeerRecord{peer}, MigrationOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if before.DefaultProfileID != cfg.DefaultProfileID || before.Policies[peer.DeviceID].Routes[0].ProfileID != tc.selected || before.WSS[tc.fallback] == "" {
				t.Fatal("V1 projection differs from legacy selection")
			}
			if tc.port == 0 {
				if len(before.Listeners) != 0 {
					t.Fatal("opened a listener on WSS")
				}
			} else if len(before.Listeners) != 1 || int(before.Listeners[0].Listener.Port) != tc.port || before.Listeners[0].Listener.Transport != chosen.Endpoints[0].Transport {
				t.Fatal("incorrect listener projection")
			}
		})
	}

	// The historical --signal override discards all direct routes.
	raw := migrationFixture(t, "RT-T02")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "signal-profiles.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	opt := residentOptions{dir: dir, signal: "wss://203.0.113.9"}
	run, err := opt.resolveRuntime(nil)
	if err != nil {
		t.Fatal(err)
	}
	before, err := ComputeEffectiveV1(raw, []rendezvous.PeerRecord{peer}, MigrationOptions{SignalURL: opt.signal})
	if err != nil {
		t.Fatal(err)
	}
	if before.WSS[before.DefaultProfileID] != peerProfile(run.profiles, peer.DeviceID).URL || len(before.Listeners) != 0 || len(before.WSS) != 1 {
		t.Fatal("legacy CLI projection changed")
	}
}

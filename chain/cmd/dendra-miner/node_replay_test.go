package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
)

func TestUpgradeReplayNeedsPostPlanTrust(t *testing.T) {
	for _, tc := range []struct {
		name           string
		trust, applied uint64
		unread, pass   bool
	}{
		{"replay", 0, 200, false, false}, {"before", 199, 200, false, false}, {"at halt", 200, 200, false, true},
		{"unread", 201, 0, true, false}, {"pending", 201, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newNIWorld(t)
			w.net.ConfigURL = "https://info.example.invalid/network-info.txt"
			w.answers[w.net.ConfigURL] = "STATESYNC_TRUST_HEIGHT=200\n"
			h := w.nodeHome()
			h.replayFloor = func() (uint64, error) {
				if tc.unread {
					return 0, errors.New("unread applied height")
				}
				if tc.applied == 0 {
					return 0, errors.New("plan still pending")
				}
				return tc.applied, nil
			}
			if tc.trust == 0 {
				w.net.StateSyncRPC = nil
			} else {
				for _, s := range w.net.StateSyncRPC {
					w.answers[s+"/status"] = niStatus(niChain, tc.trust+nodeTrustLag)
					w.answers[s+"/block?height="+fmt.Sprint(tc.trust)] = niBlock(tc.trust, niHashA)
				}
			}
			err := prepareNodeHome(h)
			if (err == nil) != tc.pass || !tc.pass && w.inits != 0 {
				t.Fatalf("prepared=%d, error=%v", w.inits, err)
			}
		})
	}
}

func TestRegisteredReplayFloor(t *testing.T) {
	for _, tc := range []struct {
		name, manifest string
		want           uint64
		pass           bool
	}{
		{"genesis", "plans=\n", 0, true}, {"missing manifest", "", 0, false},
		{"earlier plan only", "plans=epoch-17-earlier epoch-18-next\n", 0, false},
		{"unread", "plans=epoch-18-unknown\n", 0, false}, {"malformed", "plans=other\n", 0, false},
		{"current applied", "plans=epoch-17-earlier epoch-18-applied\n", 300, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := registeredReplayFloor(tc.manifest, 18, func(p string) (uint64, error) {
				switch p {
				case "epoch-17-earlier":
					return 100, nil
				case "epoch-18-applied":
					return 300, nil
				case "epoch-18-next":
					return 0, nil
				}
				return 0, errors.New("unread")
			})
			if (err == nil) != tc.pass || h != tc.want {
				t.Fatalf("floor %d, error %v", h, err)
			}
		})
	}
}

func TestUpgradeReplayNeedsPublishedSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, info string
		pass       bool
	}{
		{"missing", "", false}, {"unread", "STATESYNC_TRUST_HEIGHT=unknown\n", false},
		{"old", "STATESYNC_TRUST_HEIGHT=199\n", false},
		{"duplicate", "STATESYNC_TRUST_HEIGHT=199\nSTATESYNC_TRUST_HEIGHT=200\n", false},
		{"at migration", "STATESYNC_TRUST_HEIGHT=200\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newNIWorld(t)
			w.net.ConfigURL = "https://info.example.invalid/network-info.txt"
			if tc.info != "" {
				w.answers[w.net.ConfigURL] = tc.info
			}
			h := w.nodeHome()
			h.replayFloor = func() (uint64, error) { return 200, nil }
			err := prepareNodeHome(h)
			if (err == nil) != tc.pass || !tc.pass && w.inits != 0 {
				t.Fatalf("snapshot %s: prepared=%d, error=%v", tc.name, w.inits, err)
			}
		})
	}
}

func TestHaltProbeRequiresPreparedMainnet(t *testing.T) {
	w := newNIWorld(t)
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	if err := checkHaltHome(w.home, w.net); err != nil {
		t.Fatal(err)
	}
	foreign := *w.net
	foreign.ChainID = "another"
	if err := checkHaltHome(w.home, &foreign); err == nil {
		t.Fatal("foreign home accepted")
	}
	if err := os.WriteFile(filepath.Join(w.home, "config", "genesis.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkHaltHome(w.home, w.net); err == nil {
		t.Fatal("foreign genesis accepted")
	}
}

func TestShippedMainnetArrival(t *testing.T) {
	dir := t.TempDir()
	nets := filepath.Join(dir, "networks")
	if err := os.Mkdir(nets, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"deploy/networks/mainnet.conf", "deploy/networks/mainnet.conf.sig", "docker/RELEASE_SIGNERS"} {
		data, err := os.ReadFile(filepath.Join("../../..", name))
		if err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(nets, filepath.Base(name))
		if filepath.Base(name) == "RELEASE_SIGNERS" {
			dest = config.SignersFile(nets)
		}
		if err := os.WriteFile(dest, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	n, err := config.LoadNetwork(nets, "mainnet")
	if err != nil {
		t.Fatal(err)
	}
	w := newNIWorld(t)
	w.net = n
	h := w.nodeHome()
	h.replayFloor = func() (uint64, error) { return 200, nil }
	err = prepareNodeHome(h)
	if !errors.Is(err, errTransient) || !strings.Contains(err.Error(), "two declared RPC hosts") || w.inits != 0 {
		t.Fatalf("fresh successor accepted an unconfirmed trust point: %v", err)
	}
}

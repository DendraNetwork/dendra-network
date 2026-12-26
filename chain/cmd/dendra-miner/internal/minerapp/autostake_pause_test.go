//go:build linux

package minerapp

import (
	"fmt"
	"strings"
	"testing"
)

// The page says when the saved settings cannot be read (the staking is paused) and keeps the form, so that saving a
// choice resumes it; a withdrawal pause names the command that reads the chain and lifts it.
func TestAutoStakePageSaysThePauses(t *testing.T) {
	s := rig(t)
	doc := fmt.Sprintf(stakeDoc, operator, operator, true, "99980000", "500000000")
	put(t, slotDir(s), "stake-read", `{"auto_stake":{"mode":"unreadable"},`+doc[1:])
	body := exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil).Body.String()
	for _, want := range []string{"saved settings could not be read", "Nothing is staked until you save a choice", `id="save-auto-stake"`} {
		if !strings.Contains(body, want) {
			t.Errorf("unreadable settings: the page lacks %q", want)
		}
	}
	put(t, slotDir(s), "stake-read", `{"auto_stake":{"mode":"minimum"},"auto_stake_paused":true,`+doc[1:])
	body = exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil).Body.String()
	if !strings.Contains(body, "<code>docker exec dendra-miner-mainnet-g1-miner-1 dendra-miner stake clear-pause</code>") || strings.Contains(body, "saved settings could not be read") {
		t.Error("a withdrawal pause does not name the command, or is mistaken for unreadable settings")
	}
}

func TestAutoStakePageShowsTheWaitingAdd(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		canSign    bool
	}{
		{"minimum", "minimum", true},
		{"unreadable settings", "unreadable", true},
		{"signing controls unavailable", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := rig(t)
			doc := fmt.Sprintf(stakeDoc, operator, operator, tc.canSign, "99980000", "500000000")
			put(t, slotDir(s), "stake-read", fmt.Sprintf(`{"auto_stake":{"mode":%q},"auto_stake_paused":true,"auto_stake_add_pending":true,`, tc.mode)+doc[1:])
			body := exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil).Body.String()
			if !strings.Contains(body, "An add-stake is waiting for confirmation") || !strings.Contains(body, "<code>docker exec dendra-miner-mainnet-g1-miner-1 dendra-miner stake clear-pause</code>") {
				t.Error("the page did not identify the waiting add-stake and name the recovery command")
			}
			if !strings.Contains(body, "see how to resume") {
				t.Error("the page did not direct the operator to the recovery instructions")
			}
		})
	}
}

func TestStakePageShowsTheSettlementReadError(t *testing.T) {
	s := rig(t)
	doc := fmt.Sprintf(stakeDoc, operator, operator, false, "99980000", "500000000")
	const reason = "stake-add-height contains 1000 and the node is at block 90."
	put(t, slotDir(s), "stake-read", `{"stake_read_error":"`+reason+`","auto_stake_add_pending":true,`+doc[1:])
	body := exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil).Body.String()
	if !strings.Contains(body, reason) || strings.Contains(body, "An add-stake is waiting for confirmation") {
		t.Fatal("the stake page should show the floor error even with a marker and no signing controls")
	}
}

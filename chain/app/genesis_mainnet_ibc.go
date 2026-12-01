package app

import (
	"encoding/json"
	"fmt"
)

// IBC at the mainnet genesis (R225, 2026-11-17): closed. The interchain-accounts host and controller are off, the
// host lists no message it would run, and transfer neither sends nor receives. Opening any of them is a later
// parameter vote, not a value the genesis carries. The builder writes no value (genesis_mainnet.go): it refuses a
// table that opens one.

// checkMainnetIBCClosed refuses a table whose IBC parameters open a channel of value or of messages at genesis.
func checkMainnetIBCClosed(params map[string]json.RawMessage) error {
	var host struct {
		HostEnabled   bool     `json:"host_enabled"`
		AllowMessages []string `json:"allow_messages"`
	}
	if err := json.Unmarshal(params["interchainaccounts.host_genesis_state.params"], &host); err != nil {
		return fmt.Errorf("table: params.interchainaccounts.host_genesis_state.params: %w", err)
	}
	if host.HostEnabled {
		return fmt.Errorf("table: interchainaccounts.host_genesis_state.params.host_enabled is true, and IBC is closed at genesis (R225)")
	}
	if len(host.AllowMessages) > 0 {
		return fmt.Errorf("table: interchainaccounts.host_genesis_state.params.allow_messages lists %d message type(s), and IBC is closed at genesis (R225)", len(host.AllowMessages))
	}
	var controller struct {
		ControllerEnabled bool `json:"controller_enabled"`
	}
	if err := json.Unmarshal(params["interchainaccounts.controller_genesis_state.params"], &controller); err != nil {
		return fmt.Errorf("table: params.interchainaccounts.controller_genesis_state.params: %w", err)
	}
	if controller.ControllerEnabled {
		return fmt.Errorf("table: interchainaccounts.controller_genesis_state.params.controller_enabled is true, and IBC is closed at genesis (R225)")
	}
	var transfer struct {
		SendEnabled    bool `json:"send_enabled"`
		ReceiveEnabled bool `json:"receive_enabled"`
	}
	if err := json.Unmarshal(params["transfer.params"], &transfer); err != nil {
		return fmt.Errorf("table: params.transfer.params: %w", err)
	}
	if transfer.SendEnabled {
		return fmt.Errorf("table: transfer.params.send_enabled is true, and IBC is closed at genesis (R225)")
	}
	if transfer.ReceiveEnabled {
		return fmt.Errorf("table: transfer.params.receive_enabled is true, and IBC is closed at genesis (R225)")
	}
	return nil
}

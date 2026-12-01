package app

import (
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
)

// GenTxMessageValidator is this network's rule for the messages of a gentx, which x/genutil applies when it
// validates a genesis (`dendrad genesis validate`, mainnet-verify) and collects gentxs. A gentx holds exactly one
// message: a MsgCreateValidator, checked by the SDK's default rule, or a MsgDelegate, the treasury's bond that it
// signs offline at the genesis ceremony (docs/ECONOMIE-MAINNET.md §2). A transaction that mixes messages is refused.
// Which address may send which message, for how much and in what order is the mainnet builder's check
// (genesis_mainnet.go::checkGenTxs); InitChain delivers each gentx through the ante handler and the message server.
func GenTxMessageValidator(msgs []sdk.Msg) error {
	if len(msgs) != 1 {
		return fmt.Errorf("a gentx holds %d messages, and it holds exactly one: a MsgCreateValidator or a MsgDelegate", len(msgs))
	}
	switch m := msgs[0].(type) {
	case *stakingtypes.MsgCreateValidator:
		return genutiltypes.DefaultMessageValidator(msgs)
	case *stakingtypes.MsgDelegate:
		// MsgDelegate has no ValidateBasic in this SDK: its message server reads the addresses and the amount at
		// delivery. The same reading is made here, before a gentx enters a genesis.
		if _, err := sdk.AccAddressFromBech32(m.DelegatorAddress); err != nil {
			return fmt.Errorf("a gentx MsgDelegate has the delegator %q: %w", m.DelegatorAddress, err)
		}
		if _, err := sdk.ValAddressFromBech32(m.ValidatorAddress); err != nil {
			return fmt.Errorf("a gentx MsgDelegate has the validator %q: %w", m.ValidatorAddress, err)
		}
		if !m.Amount.IsValid() || !m.Amount.IsPositive() {
			return fmt.Errorf("a gentx MsgDelegate bonds %s, not a positive amount", m.Amount)
		}
		return nil
	default:
		return fmt.Errorf("a gentx holds a %T, and it holds a MsgCreateValidator or a MsgDelegate", msgs[0])
	}
}

// CollectGenTxMessageValidator is the rule of `dendrad genesis collect-gentxs` (cmd/dendrad/cmd/commands.go).
// collect-gentxs of SDK v0.54.4 reads every gentx as a MsgCreateValidator (x/genutil/collect.go, CollectTxs)
// and panics on any other message the rule lets through. This rule takes the validator's gentx only and
// refuses the treasury's MsgDelegate with the procedure instead: the delegation is appended to
// genutil.gen_txs after collect-gentxs, and mainnet-verify, never genesis validate alone, checks the file.
func CollectGenTxMessageValidator(msgs []sdk.Msg) error {
	if len(msgs) == 1 {
		if _, ok := msgs[0].(*stakingtypes.MsgDelegate); ok {
			return fmt.Errorf("collect-gentxs collects MsgCreateValidator gentxs only: append the treasury's MsgDelegate to genutil.gen_txs after collect-gentxs, then run dendrad genesis mainnet-verify")
		}
	}
	return genutiltypes.DefaultMessageValidator(msgs)
}

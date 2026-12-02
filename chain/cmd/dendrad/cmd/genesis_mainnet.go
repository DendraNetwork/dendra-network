package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/cosmos/cosmos-sdk/client"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"

	"github.com/DendraNetwork/dendra-network/chain/app"
)

const (
	flagMainnetTable     = "table"
	flagConversionList   = "conversion-list"
	flagConversionSHA256 = "conversion-sha256"
	flagConversionTotal  = "conversion-total"
	flagMainnetOutput    = "output"
	flagMainnetGenesis   = "genesis"
)

// mainnetGenesisCommands are the mainnet builder and its verification, under `dendrad genesis`.
func mainnetGenesisCommands(basicManager module.BasicManager, txConfig client.TxConfig) []*cobra.Command {
	return []*cobra.Command{newMainnetBuildCmd(basicManager, txConfig), newMainnetVerifyCmd(basicManager, txConfig)}
}

func addMainnetInputFlags(cmd *cobra.Command) {
	cmd.Flags().String(flagMainnetTable, "", "table of the decided mainnet values (JSON); every field is required")
	cmd.Flags().String(flagConversionList, "", "the season's conversion list (season-list.json)")
	cmd.Flags().String(flagConversionSHA256, "", "the published SHA-256 of the conversion list")
	cmd.Flags().String(flagConversionTotal, "", "the published total of the conversion list, in udndr")
	for _, f := range []string{flagMainnetTable, flagConversionList, flagConversionSHA256, flagConversionTotal} {
		_ = cmd.MarkFlagRequired(f)
	}
}

func readMainnetInputs(cmd *cobra.Command) (app.MainnetInputs, error) {
	var in app.MainnetInputs
	tablePath, _ := cmd.Flags().GetString(flagMainnetTable)
	listPath, _ := cmd.Flags().GetString(flagConversionList)
	in.ListSHA256, _ = cmd.Flags().GetString(flagConversionSHA256)
	in.ListTotalUdndr, _ = cmd.Flags().GetString(flagConversionTotal)
	var err error
	if in.Table, err = os.ReadFile(tablePath); err != nil {
		return in, err
	}
	if in.List, err = os.ReadFile(listPath); err != nil {
		return in, err
	}
	return in, nil
}

func mainnetChecks(cmd *cobra.Command, basicManager module.BasicManager, txConfig client.TxConfig) (app.MainnetChecks, map[string]json.RawMessage) {
	cdc := client.GetClientContextFromCmd(cmd).Codec
	chk := app.MainnetChecks{
		ValidateGenesis: func(s map[string]json.RawMessage) error { return basicManager.ValidateGenesis(cdc, txConfig, s) },
		DecodeTx:        func(bz []byte) (sdk.Tx, error) { return txConfig.TxJSONDecoder()(bz) },
	}
	return chk, basicManager.DefaultGenesis(cdc)
}

func newMainnetBuildCmd(basicManager module.BasicManager, txConfig client.TxConfig) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mainnet-build",
		Short: "Write the mainnet genesis from the table of decided values and the season's conversion list",
		Long: `Write the mainnet genesis from a table of decided values and the season's conversion list, checked
against its published SHA-256 and total. No value has a default: a missing field is refused. The output file
must not exist.

The table names six pockets. The reserve is the emission module's account and the community pocket is the
community pool of x/distribution: neither has an address in the table. The startup, team and treasury pockets
each carry vesting {free_udndr, periods, period_seconds} and are written as periodic vesting accounts: the
free part is spendable at genesis, the rest vests in equal periods of block time from the genesis time, the
remainder on the last one. A pocket has at most 120 periods, each of at least one day (86400 seconds). The treasury also carries genesis_bond_udndr, what it bonds to the project
validator at genesis ("0" for nothing).

The gentxs are added afterwards. The validator's gentx goes through gentx and collect-gentxs. When
genesis_bond_udndr is not "0", the treasury signs offline a MsgDelegate of exactly that amount to the
validator, for account number 0 and sequence 0 and with no fee (tx staking delegate --generate-only, then
tx sign --offline), and it is appended after the validator's gentx in genutil.gen_txs: collect-gentxs
collects MsgCreateValidator gentxs only, and refuses the delegation. Then mainnet-verify checks the final
file against the same inputs. It is required: genesis validate admits a gentx MsgDelegate in any order and
of any amount, and checks nothing of the launch's gentxs.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in, err := readMainnetInputs(cmd)
			if err != nil {
				return err
			}
			out, _ := cmd.Flags().GetString(flagMainnetOutput)
			if out == "" {
				return errors.New("--output is required")
			}
			if _, err := os.Stat(out); err == nil {
				return fmt.Errorf("%s already exists, and the builder never overwrites a genesis", out)
			}
			chk, defaults := mainnetChecks(cmd, basicManager, txConfig)
			gen, err := app.BuildMainnetGenesis(client.GetClientContextFromCmd(cmd).Codec, defaults, in, chk)
			if err != nil {
				return err
			}
			if err := gen.SaveAs(out); err != nil {
				return err
			}
			return printFileDigest(cmd, "built", out)
		},
	}
	addMainnetInputFlags(cmd)
	cmd.Flags().String(flagMainnetOutput, "", "the genesis file to write; it must not exist")
	return cmd
}

func newMainnetVerifyCmd(basicManager module.BasicManager, txConfig client.TxConfig) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mainnet-verify",
		Short: "Check a mainnet genesis file against the table and the conversion list it was built from",
		Long: `Rebuild the mainnet genesis from the table and the conversion list and compare the file to it. Only
genutil.gen_txs may differ, and it holds the launch's gentxs in their order of delivery: first the validator
pocket's MsgCreateValidator in the chain's denom, bonding at most what the pocket holds; then, when the
table's treasury genesis_bond_udndr is not "0", the treasury's MsgDelegate of exactly that amount to that
validator. Each holds one message and pays no fee; any other gentx, count or order is refused. Then InitChain
of this binary runs over the file in memory, and the app hash after the first block is printed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in, err := readMainnetInputs(cmd)
			if err != nil {
				return err
			}
			path, _ := cmd.Flags().GetString(flagMainnetGenesis)
			if path == "" {
				return errors.New("--genesis is required")
			}
			gen, err := genutiltypes.AppGenesisFromFile(path)
			if err != nil {
				return err
			}
			chk, defaults := mainnetChecks(cmd, basicManager, txConfig)
			if err := app.VerifyMainnetGenesis(client.GetClientContextFromCmd(cmd).Codec, defaults, in, chk, gen, true); err != nil {
				return err
			}
			// The comparison cannot see a gentx signed for another chain or one its pocket cannot pay: InitChain
			// of this binary, in memory, delivers each of them.
			res, err := app.InitChainMainnetGenesis(gen)
			if err != nil {
				return err
			}
			cmd.Printf("initchain: %d validator(s), app hash after block %d %X\n", res.Validators, gen.InitialHeight, res.AppHash)
			return printFileDigest(cmd, "verified", path)
		},
	}
	addMainnetInputFlags(cmd)
	cmd.Flags().String(flagMainnetGenesis, "", "the genesis file to check")
	return cmd
}

func printFileDigest(cmd *cobra.Command, what, path string) error {
	bz, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(bz)
	cmd.Printf("%s: sha256 %s  %s\n", what, hex.EncodeToString(sum[:]), path)
	return nil
}

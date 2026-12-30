package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/confine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wallet"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Show and accept recovery words only on the owner's interactive terminal.
func init() { verbs["wallet"] = walletCLI }

const walletUsage = `usage: dendra-miner wallet create [--address-out FILE]
       dendra-miner wallet sign [--config FILE] [--networks DIR] [--keydir DIR]
       dendra-miner wallet recover [--case machine|passphrase|wallet] [--config FILE] [--networks DIR] [--keydir DIR]`

func walletCLI(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, walletUsage)
		return exitRefused
	}
	switch args[0] {
	case "create":
		return walletCreateCLI(args[1:], os.Getenv)
	case "sign":
		return walletSignCLI(args[1:], os.Getenv)
	case "recover":
		return walletRecoverCLI(args[1:], os.Getenv, os.Stdout)
	}
	fmt.Fprintln(os.Stderr, walletUsage)
	return exitRefused
}

// walletTerminal checks the host and terminal before allowing access to recovery words.
var walletConfine = func(t wallet.Terminal) {
	if r := confine.Apply(true); !r.Mlockall {
		fmt.Fprintln(t, "Note: the memory of this process could not be locked against the swap (the memlock limit is too low). The words stay in this process only, which ends right after.")
	}
}

var walletTerminal = func(getenv func(string) string) (wallet.Terminal, func(), error) {
	if why := wallet.RentedHost(getenv); why != "" {
		return nil, func() {}, errors.New("no wallet is created or typed here: " + why + ". Create the wallet on your own computer (the site's wallet, https://app.dendranetwork.com/wallet/, or this kit installed there) and give this miner its address with --wallet")
	}
	return wallet.OpenTerminal()
}

func walletRefused(err error) int {
	fmt.Fprintln(os.Stderr, "wallet refused:", err)
	return exitRefused
}

func walletCreateCLI(args []string, getenv func(string) string) int {
	flags := flag.NewFlagSet("wallet create", flag.ContinueOnError)
	out := flags.String("address-out", "", "file the new wallet's address (public) is written to")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return exitRefused
	}
	t, done, err := walletTerminal(getenv)
	if err != nil {
		return walletRefused(err)
	}
	defer done()
	walletConfine(t)
	addr, err := wallet.Create(t)
	if err != nil {
		fmt.Fprintln(t, err)
		return exitFailed
	}
	if *out != "" {
		if err := os.WriteFile(*out, []byte(addr+"\n"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "the address could not be written:", err)
			return exitFailed
		}
	}
	return 0
}

// walletSettings are the settings and the network of this miner, with the network's environment set as the daemon's.
func walletSettings(conf, networks string) (*config.Settings, *config.Network, error) {
	s, err := config.Load(conf)
	if err != nil {
		return nil, nil, err
	}
	n, err := config.LoadNetwork(networks, s.Network)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range legacyEnv(s, n) {
		if err := os.Setenv(k, v); err != nil {
			return nil, nil, err
		}
	}
	return s, n, nil
}

func walletSignCLI(args []string, getenv func(string) string) int {
	flags := flag.NewFlagSet("wallet sign", flag.ContinueOnError)
	conf := flags.String("config", config.DefaultPath, "settings file")
	networks := flags.String("networks", config.NetworkDir, "directory of the kit's network files")
	keydir := flags.String("keydir", identity.DefaultKeyDir, "identity keys directory")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return exitRefused
	}
	t, done, err := walletTerminal(getenv)
	if err != nil {
		return walletRefused(err)
	}
	defer done()
	walletConfine(t)
	s, n, err := walletSettings(*conf, *networks)
	if err != nil {
		return walletRefused(err)
	}
	keyring := getenv("DENDRA_KEYRING_DIR")
	if keyring == "" {
		keyring = filepath.Join(*keydir, "cosmos")
	}
	chainID, err := pinnedChain(n.ChainID, os.Getenv(config.NodeEnv))
	if err != nil {
		return walletRefused(err)
	}
	c := &chaincli.Chain{Node: os.Getenv(config.NodeEnv), ChainID: chainID}
	plan, err := identity.PlanOwnerSign(c, *keydir, keyring, s.Owner, payoutOf(s.Wallet, s.Owner, io.Discard), ownerStakeCap(s))
	if errors.Is(err, identity.ErrNothingToSign) {
		fmt.Fprintln(t, err)
		return 0
	}
	if err != nil {
		return walletRefused(err)
	}
	fmt.Fprint(t, plan.Summary())
	if a, err := t.Line("Type yes to sign it with the wallet's 24 words, anything else to stop: "); err != nil || a != "yes" {
		fmt.Fprintln(t, "stopped: nothing was signed")
		return exitFailed
	}
	words, err := wallet.ReadPhrase(t)
	if err != nil {
		fmt.Fprintln(t, err)
		return exitFailed
	}
	key, addr, err := wallet.Key(words)
	clear(words)
	if err != nil {
		fmt.Fprintln(t, err)
		return exitFailed
	}
	defer wallet.Clear(key)
	if !strings.EqualFold(addr, s.Owner) {
		fmt.Fprintln(t, "These words identify a wallet that is not the owner of this miner. Nothing was signed. Check the paper for a different wallet or a copied word. Run "+hostcmd.Miner("wallet recover --case wallet")+" and check that the paper matches.")
		return exitRefused
	}
	_, height, err := identity.SignAndSend(c, plan, key)
	wallet.Clear(key)
	if err != nil {
		fmt.Fprintln(t, err)
		return exitFailed
	}
	fmt.Fprintf(t, "Signed and included at height %d. The key was cleared; no word and no key was written.\n", height)
	fmt.Fprintln(t, "The miner sees its registration at its next pass (within a minute) and starts mining.")
	return 0
}

// recoverCases are the three losses the guided recovery covers (decision 7).
var recoverCases = []struct{ name, title string }{
	{"machine", "this machine is lost or replaced, and the wallet's 24 words are safe"},
	{"passphrase", "the passphrase file of this machine's keys is lost, and the wallet's 24 words are safe"},
	{"wallet", "the wallet's device or app is lost, and its 24 words are on paper"},
}

func walletRecoverCLI(args []string, getenv func(string) string, out io.Writer) int {
	flags := flag.NewFlagSet("wallet recover", flag.ContinueOnError)
	which := flags.String("case", "", "machine, passphrase or wallet")
	conf := flags.String("config", config.DefaultPath, "settings file")
	networks := flags.String("networks", config.NetworkDir, "directory of the kit's network files")
	keydir := flags.String("keydir", identity.DefaultKeyDir, "identity keys directory")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return exitRefused
	}
	s, _ := config.Load(*conf)
	if *which == "" {
		t, done, err := wallet.OpenTerminal()
		if err != nil {
			fmt.Fprintln(os.Stderr, "wallet recover: name the case with --case machine, --case passphrase or --case wallet")
			return exitRefused
		}
		fmt.Fprintln(t, "What was lost?")
		for i, c := range recoverCases {
			fmt.Fprintf(t, "  %d. %s\n", i+1, c.title)
		}
		a, err := t.Line("Type 1, 2 or 3: ")
		done()
		if err != nil {
			return exitRefused
		}
		for i, c := range recoverCases {
			if a == fmt.Sprint(i+1) || a == c.name {
				*which = c.name
			}
		}
	}
	switch *which {
	case "machine", "passphrase":
		fmt.Fprint(out, recoveryAdvice(*which, s, *networks, *keydir))
		return 0
	case "wallet":
		owner := ""
		if s != nil {
			owner = s.Owner
		}
		return recoverWallet(getenv, owner, out)
	}
	fmt.Fprintln(os.Stderr, "wallet recover: the case is machine, passphrase or wallet")
	return exitRefused
}

// Recovery uses public identifiers only. Opening a keyring would need the very passphrase that may be lost.
func recoveryAdvice(which string, s *config.Settings, networks, keydir string) string {
	backup := `
Keep the original keys volume and passphrase file. The payout wallet cannot replace the creator's key.
Find this card's encrypted backup. From the release folder in a Linux or WSL shell, check it with:
  ` + hostcmd.VerifyBackup() + `
Check that the report names this card's volume and includes its keyring passphrase file. Restore the matching backup before starting a miner on a new machine.
`
	unknown := func(why string) string {
		return "The creator of the stake is unknown. " + why + " Check the original settings, card and network." + backup
	}
	// An existing wallet may still have the network recorded by an older kit.
	if s == nil || (s.Network != "mainnet" && s.Network != "testnet") {
		return unknown("The miner settings are missing or invalid.")
	}
	for _, setting := range s.Effective() {
		if setting.Key == "network" && setting.Source != "file" {
			return unknown("The settings do not name a network.")
		}
	}
	mid := identity.ResolvedIdentity(keydir)
	keys := identity.MachineKeys(identity.KeyringDirFor(keydir))
	if mid == "" || len(keys) != 1 {
		return unknown("Expected a saved miner ID and one machine address.")
	}
	n, err := config.LoadNetwork(networks, s.Network)
	if err != nil {
		return unknown("The signed network file could not be verified.")
	}
	runner, err := chaincli.NewRunner()
	if err != nil {
		return unknown("The chain reader is unavailable.")
	}
	chaincli.Use(runner)
	node, _ := s.Nodes(n)
	c := &chaincli.Chain{Node: node, ChainID: n.ChainID}
	status, err := c.Read("status")
	info := wire.Obj(status["node_info"])
	if info == nil {
		info = wire.Obj(status["NodeInfo"])
	}
	if err != nil || wire.Text(info["network"]) != n.ChainID {
		return unknown("The node did not confirm the configured chain.")
	}
	reply, err := c.Query("get-miner", mid)
	record := wire.Obj(reply["miner"])
	if err != nil || wire.Text(record["miner_id"]) != mid || wire.Text(record["operator"]) != keys[0] {
		return unknown("The registry did not confirm this miner ID and operator.")
	}
	creator := wire.Text(record["creator"])
	derived, err := identity.MinerID(creator)
	if err != nil || derived != mid {
		return unknown("The registered creator does not match the saved miner ID.")
	}
	if creator == keys[0] {
		return "This machine's key created the miner and controls its stake." + backup
	}
	payout := payoutOf(s.Wallet, s.Owner, io.Discard)
	if creator != s.Owner || wire.Text(record["payout_address"]) != payout || config.PayoutAddressWhy(payout) != "" {
		return unknown("The registered creator or payout differs from the settings.")
	}
	cap := "auto"
	if !s.StakeAuto {
		cap = fmt.Sprint(s.StakeMax)
	}
	opts := []string{"--wallet", payout, "--stake-max", cap, "--judge", s.Judge}
	if !s.AutoStake {
		opts = append(opts, "--no-auto-stake")
	}
	if s.CPUJudgeOnly() {
		opts = append(opts, "--no-gpu")
	}
	// An alternate keys directory or an unnamed container cannot identify a volume to retire.
	if keydir != identity.DefaultKeyDir || identity.KeyringDirFor(keydir) != filepath.Join(keydir, "cosmos") || hostcmd.Here().Container != "dendra-miner-"+s.Network+"-miner-1" {
		which = "machine"
	}
	return recoverMachineText(which, s.Owner, s.Network, opts...)
}

// recoverMachineText formats the replacement steps only after the registry confirms the wallet as creator.
func recoverMachineText(which, owner, network string, options ...string) string {
	here := hostcmd.Where{}
	if which == "passphrase" {
		here = hostcmd.Here()
	}
	if here.Container == "" {
		here.Container = "dendra-miner-" + network + "-miner-1"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "The chain confirms that wallet %s created the miner and controls its stake. Keep the old keys and any backup.\n", owner)
	fmt.Fprintln(&b, "On a fresh machine, check the plan from the release folder:")
	fresh := hostcmd.Where{}
	fmt.Fprintln(&b, "  "+fresh.Install("--network "+network+" --owner "+owner+" --owner-signs")+" "+strings.Join(options, " "))
	fmt.Fprintln(&b, "Check the wallet, stake limit and hardware before applying the plan. Stop the old miner if it still runs.")
	if which == "passphrase" {
		fmt.Fprintln(&b, "Only if reusing the original slot, first verify a separate backup and recover any funds on the old machine key.")
		fmt.Fprintln(&b, "After that, to retire that slot before reinstalling, run from its Compose directory:")
		fmt.Fprintln(&b, "  "+here.Compose("down"))
		fmt.Fprintln(&b, "  "+here.Docker("volume rm "+here.KeysVolume()))
	}
	fmt.Fprintln(&b, "On the replacement, check that the transaction is update-miner for the same miner and payout. Reject create-miner.")
	fmt.Fprintln(&b, "Sign offline as the log explains, or on your own trusted machine:")
	fmt.Fprintln(&b, "  "+here.Miner("wallet sign"))
	return b.String()
}

// Check the owner's written recovery words against the installed wallet on the terminal.
func recoverWallet(getenv func(string) string, owner string, out io.Writer) int {
	fmt.Fprintln(out, "The wallet is its 24 words: a lost device or app loses nothing while the paper is safe.")
	fmt.Fprintln(out, "Rebuild it from the words in the site's wallet, https://app.dendranetwork.com/wallet/ (Import a wallet), or with")
	fmt.Fprintln(out, "  dendrad keys add wallet --recover")
	fmt.Fprintln(out, "on a computer you trust. If the paper is lost too, nobody can rebuild the wallet: the miner")
	fmt.Fprintln(out, "keeps its registered payout. Only the account that created the miner can withdraw its stake.")
	t, done, err := walletTerminal(getenv)
	if err != nil {
		fmt.Fprintln(out, "The words are not checked here:", err)
		return 0
	}
	defer done()
	if a, err := t.Line("Check here that the words on paper are this miner's wallet? Type yes, or anything else to stop: "); err != nil || a != "yes" {
		return 0
	}
	walletConfine(t)
	words, err := wallet.ReadPhrase(t)
	if err != nil {
		fmt.Fprintln(t, err)
		return exitFailed
	}
	addr, err := wallet.Address(words)
	clear(words)
	if err != nil {
		fmt.Fprintln(t, err)
		return exitFailed
	}
	switch {
	case owner == "":
		fmt.Fprintf(t, "These words are the wallet %s. This machine names no owner, so it is not compared.\n", addr)
	case strings.EqualFold(addr, owner):
		fmt.Fprintf(t, "These words are the wallet %s, the configured owner: the paper is right.\n", addr)
	default:
		fmt.Fprintln(t, "These words identify a wallet that is not the owner named in the settings. Check the paper for a different wallet or a copied word. Run "+hostcmd.Miner("wallet recover --case wallet")+" and check that the paper matches.")
		return exitFailed
	}
	return 0
}

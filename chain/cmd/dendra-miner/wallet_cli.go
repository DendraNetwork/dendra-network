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
)

// `dendra-miner wallet` is the miner's wallet on its own machine, the wallet that owns the miner and is paid its
// income: create shows a new phrase once and keeps only its address, sign signs the owner's registration with the
// words typed, recover guides the three losses. Every word is shown and typed on the interactive terminal only; none is
// written, logged, put in the environment or sent to an output that is not a terminal.
func init() { verbs["wallet"] = walletCLI }

const walletUsage = `usage: dendra-miner wallet create [--address-out FILE]
       dendra-miner wallet sign [--config FILE] [--networks DIR] [--keydir DIR]
       dendra-miner wallet recover [--case machine|passphrase|wallet] [--config FILE]`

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

// walletTerminal is the terminal the words may be shown or typed on, or the refusal: a rented host (decision 4), or
// no interactive terminal.
// walletConfine is the process confinement before a word is shown or read (internal/confine: not dumpable, no core
// file, the memory locked against the swap), and a line on the terminal when the memory could not be locked.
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
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return exitRefused
	}
	// The settings are read when there are some: the commands then carry this miner's own values.
	owner, network := "", "mainnet"
	if s, err := config.Load(*conf); err == nil {
		owner, network = s.Owner, s.Network
	}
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
		fmt.Fprint(out, recoverMachineText(*which, owner, network))
		return 0
	case "wallet":
		return recoverWallet(getenv, owner, out)
	}
	fmt.Fprintln(os.Stderr, "wallet recover: the case is machine, passphrase or wallet")
	return exitRefused
}

// recoverMachineText is the guided recovery of a lost machine or a lost passphrase: the miner, its stake and its
// income belong to the wallet, so a new machine key takes the operator's place with an update-miner the wallet signs.
func recoverMachineText(which, owner, network string) string {
	ownerArg := owner
	if ownerArg == "" {
		ownerArg = "<the wallet address you wrote down with the words>"
	}
	// A new machine starts with one card and this one's place says nothing about it.
	here := hostcmd.Where{}
	if which == "passphrase" {
		here = hostcmd.Here()
	}
	if here.Container == "" {
		here.Container = "dendra-miner-" + network + "-miner-1"
	}
	var b strings.Builder
	if which == "machine" {
		fmt.Fprintln(&b, "The machine is lost: the miner, its stake and its income belong to the wallet, not to the machine.")
		fmt.Fprintln(&b, "A new machine takes its place; the old machine's key stops being the operator.")
		fmt.Fprintln(&b, "")
		fmt.Fprintln(&b, "1. On the new machine, from a clone of the release, install the miner naming the same wallet, with")
		fmt.Fprintln(&b, "   the --model, --judge and --stake-max of the first install:")
	} else {
		fmt.Fprintln(&b, "The passphrase file is lost: this machine's key cannot be opened again, and nobody needs it to.")
		fmt.Fprintln(&b, "This machine gets a new key, which takes the operator's place; the stake stays bonded to the wallet.")
		fmt.Fprintln(&b, "")
		fmt.Fprintln(&b, "1. The old keys volume cannot be opened without its passphrase, and the installer refuses while it is")
		fmt.Fprintln(&b, "   there. If the passphrase may be found again, copy the volume first; then stop the miner and remove it:")
		fmt.Fprintln(&b, "     "+here.Compose("down"))
		fmt.Fprintln(&b, "     "+here.Docker("volume rm "+here.KeysVolume()))
		fmt.Fprintln(&b, "   and install the miner again, naming the same wallet, with the --model, --judge and --stake-max of")
		fmt.Fprintln(&b, "   the first install:")
	}
	fmt.Fprintln(&b, "     "+here.Install("--network "+network+" --owner "+ownerArg+" --yes"))
	fmt.Fprintln(&b, "2. The miner starts, makes its new key and prepares the update-miner that names it the operator.")
	fmt.Fprintln(&b, "3. Sign it with the wallet, on that machine's own terminal (the 24 words are typed, never shown):")
	fmt.Fprintln(&b, "     "+here.Miner("wallet sign"))
	fmt.Fprintln(&b, "   or sign it offline with the wallet's own key, as the miner's log shows (owner mode).")
	fmt.Fprintln(&b, "4. Once the chain records the new key as the operator, the miner mines again; its stake and its")
	fmt.Fprintln(&b, "   payout address did not change.")
	return b.String()
}

// recoverWallet checks words on paper against this miner's wallet, on the terminal, and says how to rebuild the wallet
// from them. The key is derived for the address and cleared at once.
func recoverWallet(getenv func(string) string, owner string, out io.Writer) int {
	fmt.Fprintln(out, "The wallet is its 24 words: a lost device or app loses nothing while the paper is safe.")
	fmt.Fprintln(out, "Rebuild it from the words in the site's wallet, https://app.dendranetwork.com/wallet/ (Import a wallet), or with")
	fmt.Fprintln(out, "  dendrad keys add wallet --recover")
	fmt.Fprintln(out, "on a computer you trust. If the paper is lost too, nobody can rebuild the wallet: the miner goes")
	fmt.Fprintln(out, "on mining and being paid where its payout address says, but its stake cannot be withdrawn.")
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
		fmt.Fprintf(t, "These words are the wallet %s, the owner of this miner: the paper is right.\n", addr)
	default:
		fmt.Fprintln(t, "These words identify a wallet that is not the owner of this miner. Check the paper for a different wallet or a copied word. Run "+hostcmd.Miner("wallet recover --case wallet")+" and check that the paper matches.")
		return exitFailed
	}
	return 0
}

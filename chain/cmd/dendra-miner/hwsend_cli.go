package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
)

func init() { verbs["hwsend"] = hwsendCLI }

// hwsendSign signs as hw_sender.py::_sign_default does when no identity is open yet: the keyring the disk
// holds (DENDRA_KEYRING_DIR, else DENDRA_HOME, else the key directory), the key's address read again from
// it, and the account read again, each round. `run` opens the identity once and uses hwsend.Open instead.
func hwsendSign(keydir string) func([]byte, string, string, uint64, string) (map[string]string, error) {
	keyring := os.Getenv("DENDRA_KEYRING_DIR")
	if keyring == "" {
		keyring = env("DENDRA_HOME", keydir)
	}
	return func(body []byte, ident, kind string, height uint64, node string) (map[string]string, error) {
		backend, pass, err := resolveKeyring(keyring)
		if err != nil {
			return nil, err
		}
		c := &chaincli.Chain{ID: ident, KeyDir: keyring, Backend: backend, Pass: pass, Node: node}
		o, _, err := command(c.Input(), append([]string{"keys", "show", ident, "-a"}, c.KeyFlags()...)...)
		if err != nil {
			return nil, fmt.Errorf("the key is not readable: %w", err)
		}
		address := strings.TrimSpace(o)
		if address == "" {
			return nil, errors.New("the key has no address")
		}
		s := &relay.Signer{Chain: c, Address: address, Dir: keydir}
		return s.SignAt(kind, ident, body, height)
	}
}

// hwsendCLI is hw_sender.py::main: one round with --once (exit 0 sent, 1 otherwise), else rounds until
// stopped. --registry-to sends the health read and the report to a loopback address, for the bench only.
func hwsendCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner hwsend", flag.ContinueOnError)
	id := flags.String("id", "", "the identity (the one the daemon resolved wins)")
	keydir := flags.String("keydir", "/data/keys", "identity keys directory")
	once := flags.Bool("once", false, "one round, then exit 0 sent, 1 otherwise")
	registryTo := flags.String("registry-to", "", "send to this registry instead (bench only, needs DENDRA_ALLOW_MOCK=1)")
	if err := flags.Parse(args); err != nil {
		return exitRefused
	}
	if *id == "" || flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "invalid hwsend arguments")
		return exitRefused
	}
	if verbSettings == nil && *registryTo == "" {
		fmt.Fprintln(os.Stderr, "the report requires a signed network declaration")
		return exitRefused
	}
	if *registryTo != "" && (os.Getenv("DENDRA_ALLOW_MOCK") != "1" || !hwsend.BenchTarget(*registryTo)) {
		fmt.Fprintln(os.Stderr, "--registry-to is a bench option: a loopback address, with DENDRA_ALLOW_MOCK=1")
		return exitRefused
	}
	// An absent dendrad is a node not read (no-chain), as hw_sender.py reads it, not a refusal at startup.
	if runner, err := chaincli.NewRunner(); err == nil {
		chaincli.Use(runner)
	}
	e := environment()
	d := hwsend.NewDeps(e, hwsendSign(*keydir))
	if e["DENDRA_CHAIN_ID"] == "dendra" && verbSettings != nil && !verbSettings.CPUJudgeOnly() {
		id := ""
		if len(verbSettings.Models) > 0 {
			id = verbSettings.Models[0]
		}
		d.WorkPolicy = func() (string, string) { return models.ProcessGate().WorkReport(id) }
	}
	if *registryTo != "" {
		d = hwsend.Bench(d, hwsend.ReportURLOf(e), strings.TrimRight(*registryTo, "/"))
	}
	status := env(hwsend.StatusFileEnv, hwsend.StatusFileDefault)
	if *once {
		res := hwsend.OneRound(*id, *keydir, e, d)
		hwsend.WriteStatus(status, res)
		fmt.Println(hwsend.LineOf(res, hwsend.NextDelay(res.Outcome(), 1)))
		if res.Outcome() == hwsend.Sent {
			return 0
		}
		return 1
	}
	s := &hwsend.Sender{Asked: *id, Keydir: *keydir, Status: status, Env: e, Deps: d, Log: func(l string) { fmt.Println(l) }}
	delay := s.First()
	for {
		time.Sleep(delay)
		_, delay = s.Round()
	}
}

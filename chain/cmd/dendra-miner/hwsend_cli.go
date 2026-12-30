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

// hwsendSign reopens the keyring and rereads the account on every standalone reporting round.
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

// hwsendCLI runs one round with --once (exit 0 sent, 1 otherwise), else rounds until
// stopped.
func hwsendCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner hwsend", flag.ContinueOnError)
	id := flags.String("id", "", "the identity (the one the daemon resolved wins)")
	keydir := flags.String("keydir", "/data/keys", "identity keys directory")
	once := flags.Bool("once", false, "one round, then exit 0 sent, 1 otherwise")
	if err := flags.Parse(args); err != nil {
		return exitRefused
	}
	if *id == "" || flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "invalid hwsend arguments")
		return exitRefused
	}
	if verbSettings == nil {
		fmt.Fprintln(os.Stderr, "the report requires a signed network declaration")
		return exitRefused
	}
	// A missing dendrad leaves the chain unread (no-chain). The sender can still start.
	if runner, err := chaincli.NewRunner(); err == nil {
		chaincli.Use(runner)
	}
	e := environment()
	d := hwsend.NewDeps(e, hwsendSign(*keydir))
	if e["DENDRA_CHAIN_ID"] == "dendra" && !verbSettings.CPUJudgeOnly() {
		id := ""
		if len(verbSettings.Models) > 0 {
			id = verbSettings.Models[0]
		}
		d.WorkPolicy = func() (string, string) { return models.ProcessGate().WorkReport(id) }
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

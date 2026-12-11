package main

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
)

func init() { verbs["presence"] = presenceCLI }

// openPresence opens the presence task of one existing identity, for `run` and for the verb: its signing
// keyring, the chain id pinned by the configuration, its VRF key (never rewritten from here), the served
// model's engine, the drain signal of its key directory, and the two guards of a proof (presence.Gate: the
// registry records this miner, and anchors this node's encryption key). note receives the state notes (the
// "presence", "chain_epoch" and "kit_cli" blocks of the state document), log the daemon's lines.
func openPresence(id, dir string, note func(string, map[string]any), log func(string)) (*presence.Task, error) {
	c, sk, err := openJudgeIdentity(id, dir)
	if err != nil {
		return nil, err
	}
	defer clear(sk)
	raw, err := loadSecret(filepath.Join(dir, id+".vrf"), c.Pass, "dendra-vrf", "")
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	vsk, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(vsk) != 64 {
		return nil, fmt.Errorf("VRF identity unreadable")
	}
	e := engine{Name: "ollama", Endpoint: env("OLLAMA_ENDPOINT", "http://localhost:11434"), Model: env("OLLAMA_MODEL", "llama3.1:8b-instruct-q4_K_M"),
		EmbedMode: strings.ToLower(env("DENDRA_EMBED_MODE", "hash")), EmbedModel: os.Getenv("DENDRA_EMBED_API_MODEL")}
	if e.EmbedMode == "st" {
		clear(vsk)
		return nil, fmt.Errorf("sentence-transformers embedding is outside this port")
	}
	gen := presence.Generator{Endpoint: e.Endpoint, Model: e.Model}
	// The bound is read at each probe, as miner.py::presence_probe reads it.
	rec := &presence.Recorder{Probe: presence.Serving(func() presence.Reading {
		return presence.ProbeGeneration(gen, presence.Bound(log), time.Now)
	}, e.Embedding)}
	ch := c.Chain
	cli := cliChain{&ch}
	// One reader for the challenge and the epoch: both carry the node flags, as every query of the reference
	// does. The help of this kit's dendrad reads no node (miner.py::KitCli.has), nor does KitCLI.
	read := presence.Reader(cli)
	keyring := identity.Keyring{Dir: c.KeyDir, Backend: c.Backend, Pass: c.Pass}
	state, address := keyring.ReadKey(id)
	if state != identity.KeyPresent {
		clear(vsk)
		return nil, fmt.Errorf("signing identity unreadable: %s", address)
	}
	gate := proofGate(&ch, address, sk, vsk)
	p := &presence.Prover{ID: id, Dir: dir, VSK: vsk, Chain: cli, Probe: rec.Run, Prove: vrfProve, Note: note, Log: log,
		Hold: presence.DrainHold(dir), Allowed: gate.Allowed}
	if c.ChainID == "dendra" && (verbSettings == nil || !verbSettings.CPUJudgeOnly()) {
		p.Allowed = func() (bool, string) {
			if verbSettings == nil || len(verbSettings.Models) == 0 {
				return false, "Run the installer to restore the mainnet model settings."
			}
			id := verbSettings.Models[0]
			v := models.ProcessGate().Verdict(&ch, models.RoleWork, id, id)
			if !v.Serve {
				return false, v.Why()
			}
			return gate.Allowed()
		}
		if verbSettings != nil && len(verbSettings.Models) > 0 {
			gen.Model = verbSettings.Models[0]
			gen.Endpoint = verbSettings.Engine
		}
	}
	return &presence.Task{Prover: p, Epoch: &presence.Epoch{Run: read, Note: note, Log: log},
		CLI: &presence.KitCLI{Run: runAnswer, Note: note, Log: log}, Kit: kit.Version(env("DENDRA_KIT_VERSION_FILE", kit.VersionFile))}, nil
}

// presenceCLI drives the presence task of one identity, one turn per clock reading of --times (Unix
// seconds, comma separated; one turn now without it). It sends real proofs: the bench points it at a double
// of the chain.
func presenceCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner presence", flag.ContinueOnError)
	id := flags.String("id", "", "registered miner")
	dir := flags.String("keydir", "", "existing miner keys directory")
	times := flags.String("times", "", "the clock of each turn, Unix seconds, comma separated")
	notes := flags.String("notes", "", "file that receives the state notes, one JSON object per line")
	if err := flags.Parse(args); err != nil {
		return exitRefused
	}
	var clock []time.Time
	for _, s := range strings.Split(*times, ",") {
		if strings.TrimSpace(s) == "" {
			continue
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 || f > 1e11 {
			fmt.Fprintln(os.Stderr, "invalid --times")
			return exitRefused
		}
		clock = append(clock, time.Unix(0, int64(f*1e9)))
	}
	if len(clock) == 0 {
		clock = []time.Time{time.Now()}
	}
	if !safeKey.MatchString(*id) || *dir == "" || flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "invalid presence arguments")
		return exitRefused
	}
	var sink *os.File
	if *notes != "" {
		f, err := os.OpenFile(*notes, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
		if err != nil {
			fmt.Fprintln(os.Stderr, "notes file:", err)
			return exitRefused
		}
		defer f.Close()
		sink = f
	}
	note := func(name string, v map[string]any) {
		if sink == nil {
			return
		}
		b, _ := json.Marshal(map[string]any{name: v})
		_, _ = sink.Write(append(b, '\n'))
	}
	t, err := openPresence(*id, *dir, note, func(s string) { fmt.Println(s) })
	if err != nil {
		fmt.Fprintln(os.Stderr, "presence startup:", err)
		return exitRefused
	}
	defer clear(t.Prover.VSK)
	for _, now := range clock {
		t.Pass(now)
	}
	return exitStopped
}

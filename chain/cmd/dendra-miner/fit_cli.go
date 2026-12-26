package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/fit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
)

func init() { verbs["fit"] = fitCLI }

// fitDeps are what `fit` reads the machine and the chain through; a test fabricates them. chain gives the
// chain the model registry is read through, for the node the operator named ("" for the chain CLI's own).
type fitDeps struct {
	run            hw.Run
	chain          func(node string) (models.Chain, error)
	env            map[string]string
	root           string
	stdout, stderr io.Writer
}

// registryChain is the chain `fit` reads the registry through: the chain CLI, dendrad, pointed at node.
func registryChain(node string) (models.Chain, error) {
	runner, err := chaincli.NewRunner()
	if err != nil {
		return nil, err
	}
	chaincli.Use(runner)
	return &chaincli.Chain{Node: node}, nil
}

// fitCLI is the choice of G128 on this machine. `fit` reads the cards (nvidia-smi, as the hardware reading
// does) and the chain's model registry (through the node of --node, else DENDRA_NODE, else the chain CLI's
// own), and names the model the kit serves by default: the largest text model of the registry, in force and
// declarable now, whose budget (fit.Entry.NeedMB: its weights, the embedder, the engine's overhead and its KV cache at the
// pinned context; its min_mem_mb when the record has no weights artifact) fits the memory the card reports free, with the settings its compute
// configuration pins (context_tokens, parallel_slots). `--model <id>` takes another model of the registry. It
// signs nothing and writes nothing. `--catalog <file>` reads a JSON list of {id, min_mem_mb} instead of the
// registry, for the benches that run off the chain; its entries pin no settings, so the pick starts from the
// kit's safe fallback. Exit 0: a model that fits; 1: none fits, or the operator's does not, the card too small
// even empty or giving up memory to a display it drives (R227); 2: refused (a flag, the catalog file, an
// unknown model); 3: not decided (the cards could not be read, the registry could not be read or lists no
// model the kit can pick, or something holds the memory of a card that would fit a model empty, possibly this
// miner's own engine).
func fitCLI(args []string) int {
	return fitMain(fitDeps{run: hw.Exec, chain: registryChain, env: environment(), root: "/", stdout: os.Stdout, stderr: os.Stderr}, args)
}

func fitMain(d fitDeps, args []string) (code int) {
	defer func() {
		switch code {
		case exitRefused:
			fmt.Fprintln(d.stderr, "Check for missing or conflicting options with "+hostcmd.Miner("fit --help")+". Retry with "+hostcmd.Miner("fit --json")+" and check the selected model.")
		case exitFailed, exitUnproven:
			fmt.Fprintln(d.stderr, "Check the driver and memory with nvidia-smi. After correcting the problem, run "+hostcmd.Miner("fit --json")+" and check the model and free memory.")
		}
	}()
	flags := flag.NewFlagSet("dendra-miner fit", flag.ContinueOnError)
	flags.SetOutput(d.stderr)
	catalog := flags.String("catalog", "", "bench option: read a JSON list of {id, min_mem_mb} instead of the model registry")
	node := flags.String("node", "", "the node to read the model registry from (default: DENDRA_NODE, else the chain CLI's own)")
	model := flags.String("model", "", "serve this model of the registry instead of the largest that fits")
	asJSON := flags.Bool("json", false, "print the choice as JSON")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		fmt.Fprintln(d.stderr, "fit takes optionally --node <rpc>, --model <id> and --json (or --catalog <file> for a bench)")
		return exitRefused
	}
	// cat is what the choice is made among: the registry's records, or the table of a file the operator asked for.
	var cat fit.Catalog
	var registry *fit.RegistryCatalog
	if *catalog != "" {
		if *node != "" {
			fmt.Fprintln(d.stderr, "refused: --node names the node the registry is read from, and --catalog reads no registry: give one of them")
			return exitRefused
		}
		raw, err := os.ReadFile(*catalog)
		if err != nil {
			fmt.Fprintln(d.stderr, "refused: the catalog is unread:", err)
			return exitRefused
		}
		table, err := fit.ReadTable(raw)
		if err != nil {
			fmt.Fprintln(d.stderr, "refused:", err)
			return exitRefused
		}
		cat = table
	}
	state, reason, hwCards := hw.ReadCards(d.env, d.run, d.root)
	switch {
	case state != "read" && reason == "no_driver":
		// The probe reads a machine with no nvidia-smi as one without a card (deploy/hw_probe.sh): a verdict.
		fmt.Fprintln(d.stderr, "this machine has no NVIDIA card the kit can use (nvidia-smi is not found): a miner needs one; if the machine has a card, install its NVIDIA driver and run fit again")
		return exitFailed
	case state != "read":
		fmt.Fprintf(d.stderr, "the cards could not be read (%s): nothing is chosen\n", reason)
		return exitUnproven
	case len(hwCards) == 0:
		fmt.Fprintln(d.stderr, "this machine has no NVIDIA card (the installer found none): a miner needs one")
		return exitFailed
	}
	free, err := fit.ReadFree(d.run)
	if err != nil {
		fmt.Fprintln(d.stderr, "the free memory of the cards could not be read: nothing is chosen:", err)
		return exitUnproven
	}
	cards, unread := fit.FromHW(hwCards, free)
	for _, u := range unread {
		fmt.Fprintf(d.stderr, "card %s left out: %s\n", u.Fingerprint, u.Why)
	}
	display := fit.ReadDisplay(d.run)
	if cat == nil {
		// The registry is read after the cards: a machine without a card gets its verdict without a node.
		if *node == "" {
			*node = d.env[config.NodeEnv]
		}
		c, err := d.chain(*node)
		if err != nil {
			fmt.Fprintf(d.stderr, "the model registry could not be read (the chain CLI is not usable: %v): nothing is chosen; install dendrad (the kit's installer does) and run fit again\n", err)
			return exitUnproven
		}
		registry = &fit.RegistryCatalog{Chain: c}
		cat = registry
	}
	ch, err := fit.PickFrom(cards, cat, *model)
	if registry != nil {
		left := registry.Left()
		for _, x := range left {
			// A judge or an embedder, a model revoked or not active yet is the ordinary case and is not
			// reported; a record that should be a candidate and is not usable is, and so is every record when
			// the registry gave nothing to choose from.
			if x.Notable || errors.Is(err, fit.ErrRegistryEmpty) {
				fmt.Fprintf(d.stderr, "[i] registry model %s is left out of the choice: %s\n", x.ID, x.Why)
			}
		}
	}
	var nf *fit.NothingFitsError
	switch {
	case errors.Is(err, fit.ErrNoCard):
		fmt.Fprintln(d.stderr, "no card could be read: nothing is chosen")
		return exitUnproven
	case errors.Is(err, fit.ErrRegistryUnread):
		fmt.Fprintf(d.stderr, "nothing is chosen: %v\nthe choice is made among the models of the registry, which this machine could not read: check that the node answers (--node <rpc>, or DENDRA_NODE) and run fit again\n", err)
		return exitUnproven
	case errors.Is(err, fit.ErrRegistryEmpty):
		fmt.Fprintf(d.stderr, "nothing is chosen: %v\nthis is no verdict on the card: run "+hostcmd.Update("")+" and then fit again; if it stays so, the registry lists no model for this network yet\n", err)
		return exitUnproven
	case errors.As(err, &nf) && nf.IfEmpty != nil && display[nf.IfEmptyCard.Fingerprint]:
		// R227: the headroom stays, and a card that drives a display gives up what the display holds for as
		// long as it is on. A verdict the operator can read, not a memory error once the engine loads.
		fmt.Fprintf(d.stderr, "%v: this card drives a display, and with the display on it offers %d MB while the smallest model needs %d MB (%s would fit it with nothing else on it). A card of this size that drives a display serves no model: %s, then run fit again (if this miner's engine runs on the card too, stop it first)\n", fit.ErrNothingFits, nf.UsableMB, nf.SmallestMB, nf.IfEmpty.ID, moveDisplay)
		return exitFailed
	case errors.As(err, &nf) && nf.IfEmpty != nil:
		// Not a verdict on the card: something holds its memory, and it may be this miner's engine, whose
		// own model the choice would read as another use.
		fmt.Fprintf(d.stderr, "nothing is chosen: %v\nwith nothing else on the card, %s would fit. Something holds the card's memory now; if it is this miner's own engine, stop the miner and its engine and run fit again%s\n", err, nf.IfEmpty.ID, displayHint(display, nf.IfEmptyCard))
		return exitUnproven
	case errors.Is(err, fit.ErrNothingFits):
		fmt.Fprintln(d.stderr, err)
		return exitFailed
	case err != nil:
		fmt.Fprintln(d.stderr, "refused:", err)
		return exitRefused
	}
	if *asJSON {
		doc := map[string]any{"model": ch.Entry.ID, "min_mem_mb": ch.Entry.MinMemMB, "need_mb": ch.Entry.NeedMB(), "operator": ch.Operator,
			"fits": ch.Fits, "usable_mb": ch.UsableMB, "card": ch.Card.Name, "card_total_mb": ch.Card.TotalMB,
			"card_used_mb": ch.Card.UsedMB, "env": ch.Settings.Env(), "settings_from": settingsFrom(ch)}
		b, _ := json.Marshal(doc)
		fmt.Fprintln(d.stdout, string(b))
	} else {
		fmt.Fprintf(d.stdout, "model %s (needs %d MB) on %s: %d MB of %d MB usable, %d MB in use elsewhere\n",
			ch.Entry.ID, ch.Entry.NeedMB(), ch.Card.Name, ch.UsableMB, ch.Card.TotalMB, ch.Card.UsedMB)
		for _, e := range ch.Settings.Env() {
			fmt.Fprintln(d.stdout, "setting", e)
		}
		fmt.Fprintf(d.stdout, "settings from: %s\n", settingsFrom(ch))
	}
	if registry != nil && !ch.Pinned {
		fmt.Fprintf(d.stderr, "[!] the registry record of %s has no compute configuration: fit starts it from the kit's safe fallback (%d request at a time, a %d token context), and the kit will not serve it until the record carries one\n", ch.Entry.ID, ch.Settings.NumParallel, ch.Settings.ContextTokens)
	}
	if !ch.Fits {
		fmt.Fprintf(d.stderr, "The card offers %d MB. %s needs %d MB available.\n", ch.UsableMB, ch.Entry.ID, ch.Entry.NeedMB())
	}
	if !ch.Fits && ch.FitsIfEmpty && display[ch.Card.Fingerprint] {
		fmt.Fprintf(d.stderr, "[!] %s does not fit: this card drives a display, and with the display on it is short by %d MB. A card that drives a display gives up that memory for as long as it is on: %s, then run fit again (if this miner's engine runs on the card too, stop it first)\n", ch.Entry.ID, ch.ShortMB, moveDisplay)
		return exitFailed
	}
	if !ch.Fits && ch.FitsIfEmpty {
		fmt.Fprintf(d.stderr, "%s does not fit now (short by %d MB) and would with nothing else on the card: something holds its memory; if it is this miner's own engine, stop the miner and its engine and run fit again%s\n", ch.Entry.ID, ch.ShortMB, displayHint(display, ch.Card))
		return exitUnproven
	}
	if !ch.Fits {
		fmt.Fprintf(d.stderr, "[!] %s does not fit: short by %d MB (it needs %d MB free, on a card of at least %d MB), the engine would fail to load it or spill it to the CPU\n", ch.Entry.ID, ch.ShortMB, ch.Entry.NeedMB(), ch.Entry.ClassMB())
		return exitFailed
	}
	if !ch.Operator && ch.EmptyEntry != nil && ch.EmptyEntry.NeedMB() > ch.Entry.NeedMB() {
		if display[ch.Card.Fingerprint] {
			fmt.Fprintf(d.stderr, "[i] this card drives a display: %d MB of it are in use, which costs the pick %s (with nothing else on it: %s); to serve the larger model, %s and run fit again\n", ch.Card.UsedMB, ch.Entry.ID, ch.EmptyEntry.ID, moveDisplay)
		} else {
			fmt.Fprintf(d.stderr, "[i] %d MB of the card are in use elsewhere, which costs the pick %s (with nothing else on it: %s); if that is this miner's own engine, stop it and run fit again%s\n", ch.Card.UsedMB, ch.Entry.ID, ch.EmptyEntry.ID, displayHint(display, ch.Card))
		}
	}
	return exitStopped
}

// settingsFrom says where the settings of a choice come from: the registry's compute configuration of the
// model, or the kit's safe fallback when the entry pins none.
func settingsFrom(ch fit.Choice) string {
	if ch.Pinned {
		return "registry"
	}
	return "fallback"
}

// moveDisplay is what frees the memory a display holds.
const moveDisplay = "connect the display to another card or to the processor's graphics"

// displayHint names the display as a cause when the driver did not say whether the card drives one: unknown
// is not "no display". A card read as driving none gets no hint.
func displayHint(display map[string]bool, c fit.Card) string {
	if _, known := display[c.Fingerprint]; known {
		return ""
	}
	return "; if the card drives a display, " + moveDisplay
}

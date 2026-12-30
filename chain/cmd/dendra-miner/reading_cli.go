package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Host scripts parse these lines and exit codes to read daemon and judge state.
func init() { verbs["reading"] = readingCLI }

func readingCLI(args []string) int {
	if len(args) == 0 {
		return readingUsage()
	}
	flags := flag.NewFlagSet("dendra-miner reading", flag.ContinueOnError)
	file := flags.String("file", status.DefaultPath, "the state document")
	judgeState := flags.String("judge-state", selftest.JudgeStatePath(processEnv()), "the judge state (judge-ledger)")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
		return readingUsage()
	}
	switch args[0] {
	case "registration":
		fmt.Println(registrationWord(readDocument(*file, true)))
		return exitStopped
	case "drain":
		fmt.Println(drainWord(readDocument(*file, true)))
		return exitStopped
	case "kit":
		d := readDocument(*file, false)
		if d == nil {
			return exitUnproven
		}
		fmt.Println(kitLine(d))
		return exitStopped
	case "judge-ledger":
		b, code := judgeLedgerLine(*judgeState)
		fmt.Println(string(b))
		return code
	}
	return readingUsage()
}

func readingUsage() int {
	fmt.Fprintln(os.Stderr, "usage: dendra-miner reading registration|drain|kit [--file F] | judge-ledger [--judge-state F]")
	return exitRefused
}

// readDocument returns nil when the state is unreadable or fails a required freshness check.
func readDocument(path string, fresh bool) *status.Document {
	d, err := status.Read(path)
	if err != nil {
		return nil
	}
	if age := time.Since(d.WrittenAt); fresh && (age > status.MaxAge || age < -status.MaxAge) {
		return nil
	}
	return d
}

// kitLine reports kit_behind as true, false or null. Limit kit_latest to 32 letters, digits or ._-.
func kitLine(d *status.Document) string {
	st := wire.Obj(docBlock(d, "kit")["status"])
	w := "null"
	switch st["kit_behind"] {
	case true:
		w = "true"
	case false:
		w = "false"
	}
	latest := statusText(st["kit_latest"])
	var keep []rune
	for _, r := range latest {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || strings.ContainsRune("._-", r) {
			keep = append(keep, r)
		}
	}
	return w + " " + string(keep[:min(32, len(keep))])
}

// docBlock is one block of the document as an object: nil when it is absent, not an object, or marked unread
// (the block a task has not published yet).
func docBlock(d *status.Document, name string) wire.Object {
	if d == nil {
		return nil
	}
	raw, ok := d.Blocks[name]
	if !ok {
		return nil
	}
	b, err := wire.Parse(raw)
	if err != nil {
		return nil
	}
	if _, unread := b[status.UnreadKey]; unread {
		return nil
	}
	return b
}

// Preserve the registration words parsed by slots.sh.
func registrationWord(d *status.Document) string {
	if d == nil {
		return "unread"
	}
	if mismatch := docBlock(d, "identity")["identity_mismatch"]; mismatch != nil {
		operator, ok := wire.Obj(mismatch)["operator"].(string)
		if !ok {
			return "unread"
		}
		if operator != "" {
			return "mismatch"
		}
	}
	raw, published := d.Blocks["registration"]
	if !published {
		return "pending"
	}
	r, err := wire.Parse(raw)
	if err != nil {
		return "unread"
	}
	if _, unread := r[status.UnreadKey]; unread {
		return "pending"
	}
	switch s := r["state"]; s {
	case "registered", "refused":
		return s.(string)
	case "deferred":
		why := statusText(r["reason"])
		if why == "" {
			why = "unknown"
		}
		return "deferred:" + why
	}
	return "unread"
}

// Preserve the drain states parsed by the exit script.
func drainWord(d *status.Document) string {
	if d == nil {
		return "unread"
	}
	switch docBlock(d, "presence")["draining"] {
	case true:
		return "confirmed"
	case false:
		return "pending"
	}
	return "unread"
}

// Report the judge's abstention counters from its ledger.
func judgeLedgerLine(path string) ([]byte, int) {
	state, _ := selftest.ReadJudgeState(path)
	c := wire.Obj(state["counters"])
	out := map[string]any{"abstentions": nil, "since": nil, "last_load": nil}
	if c != nil {
		out["abstentions"], out["since"], out["last_load"] = c["abstentions"], c["since"], c["last_load"]
	}
	b, err := json.Marshal(out)
	if err != nil {
		b = []byte(`{"abstentions": null, "since": null, "last_load": null}`)
	}
	if state == nil {
		return b, exitUnproven
	}
	return b, exitStopped
}

// Kit versions and reason codes can be strings or JSON numbers.
func statusText(v any) string {
	if n, ok := v.(json.Number); ok {
		return n.String()
	}
	return wire.Text(v)
}

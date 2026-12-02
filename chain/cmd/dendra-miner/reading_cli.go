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

// The `reading` verb (G106): the readings the host's scripts made with the container's python3 on the Python
// heartbeat, made here on the Go miner's state document and judge state, so that a Go image, which has no
// Python, answers them through `docker exec`. One word or one JSON line each, in the words of the Python
// readers they stand for:
//
//	reading registration [--file F]       slots.sh::slot_registration: registered | refused | deferred:<reason> |
//	                                       mismatch | pending | unread
//	reading drain [--file F]              exit-miner.sh::drain_state: confirmed | pending | unread
//	reading kit [--file F]                miner_health.sh's reading of the daemon's kit: "<true|false|null> <latest>";
//	                                       exit 3 when the document was not read
//	reading judge-ledger [--judge-state F] dendra_app.py::_JUDGE_READER's counters: one JSON object
//	                                       {"abstentions", "since", "last_load"}; exit 3 when the judge state was not read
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

// readDocument is the state document, nil when it was not read. With fresh, the document lives in the data
// volume and outlives the process that wrote it, where the Python heartbeat lives in the container's /tmp and
// dies with it: one written more than status.MaxAge ago, or as far ahead, is not a reading of now (the rule of
// selftest.Ctx's heartbeat). The kit reading keeps the rule of the host's adapter (miner_health.sh::
// GO_STATUS_VIEW), which reads the document whatever its age.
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

// kitLine is the line miner_health.sh reads of the daemon's kit reading (its python3 reader on the flat
// heartbeat): true, false or null for kit_behind, then kit_latest kept to letters, digits and "._-", at most 32.
func kitLine(d *status.Document) string {
	st := wire.Obj(docBlock(d, "kit")["status"])
	w := "null"
	switch st["kit_behind"] {
	case true:
		w = "true"
	case false:
		w = "false"
	}
	latest := ""
	if truthyValue(st["kit_latest"]) {
		latest = pyText(st["kit_latest"])
	}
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

// registrationWord is slots.sh::slot_registration on the state document: the registration block the
// registration task publishes (state, reason), and an identity_mismatch the identity block carries, read first.
// A document that was read and carries no registration yet is pending, as a heartbeat without one is.
func registrationWord(d *status.Document) string {
	if d == nil {
		return "unread"
	}
	if m := wire.Obj(docBlock(d, "identity")["identity_mismatch"]); m != nil && truthyValue(m["operator"]) {
		return "mismatch"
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
		why := ""
		if truthyValue(r["reason"]) {
			why = pyText(r["reason"])
		}
		if why == "" {
			why = "unknown"
		}
		return "deferred:" + why
	}
	return "unread"
}

// drainWord is exit-miner.sh::drain_state on the state document: the presence block's `draining`, true
// confirmed, false pending. A Go daemon knows the drain from its first pass (presence.DrainHold), so a document
// without the field is a reading not published, unread, where the Python reader says not-draining of a
// heartbeat written by a daemon of an earlier kit.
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

// judgeLedgerLine is what dendra_app.py::_JUDGE_READER reads of the judge state: the counters' abstentions,
// since and last_load, each null when the counters are not an object. Exit 0 when the judge state was read,
// 3 when it was not (the three fields are then null, as the Python reader prints them).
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

// truthyValue is Python's bool() of a value decoded from JSON.
func truthyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// pyText is Python's str() of a value decoded from JSON, for the few shapes a reason takes.
func pyText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return x.String()
	case nil:
		return "None"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

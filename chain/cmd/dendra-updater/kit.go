package main

// The kit as kit_update.sh reads it: its .env (key=value lines, read by key and never sourced), the
// recorded re-run of its join, and the marker of an update interrupted after its checkout.

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type kit struct {
	Dir  string // $KIT: the installed kit directory, or DENDRA_MINER_KIT
	Repo string // the clone: $KIT/../..
}

func (k *kit) env() string     { return filepath.Join(k.Dir, ".env") }
func (k *kit) pending() string { return filepath.Join(k.Dir, ".kit-update.pending") }
func (k *kit) lockDir() string { return filepath.Join(k.Dir, ".kit-update.lock") }
func (k *kit) stageDir() string {
	return filepath.Join(k.Dir, "upgrade-stage")
}
func (k *kit) own() string { return filepath.Join(k.Dir, "updater") }

// project reads the installer's plain network record. A duplicate is ambiguous even
// when both lines agree. The original testnet compose has an unqualified name.
func (k *kit) project() string {
	data, err := os.ReadFile(k.env())
	if err != nil {
		return ""
	}
	var network string
	for _, line := range strings.Split(string(data), "\n") {
		value, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "DENDRA_NETWORK=")
		if !ok {
			continue
		}
		if network != "" || (value != "testnet" && value != "mainnet") {
			return ""
		}
		network = value
	}
	if network == "" {
		return ""
	}
	if network == "testnet" && filepath.Clean(k.Dir) == filepath.Join(k.Repo, "deploy", "testnet-miner") {
		return "dendra-miner"
	}
	return "dendra-miner-" + network
}

// val is kit_update.sh::kitval: the value of the first line KEY=, carriage returns dropped; "" when
// the file or the key is absent.
func (k *kit) val(key string) string {
	values, _ := readMarker(k.env())
	return values[key]
}

// set is kit_update.sh::kitset: one line KEY=value of the .env, in place (the file is rewritten whole
// into the same inode, as cat > does); every other line KEY= is dropped; unset removes them all.
func (k *kit) set(key, value string, unset bool) error {
	b, err := os.ReadFile(k.env())
	if err != nil {
		return err
	}
	var out bytes.Buffer
	seen := false
	p := key + "="
	text := string(b)
	text = strings.TrimSuffix(text, "\n")
	if len(b) > 0 {
		for _, l := range strings.Split(text, "\n") {
			if strings.HasPrefix(l, p) {
				if !seen && !unset {
					out.WriteString(p + value + "\n")
				}
				seen = true
				continue
			}
			out.WriteString(l + "\n")
		}
	}
	if !seen && !unset {
		out.WriteString(p + value + "\n")
	}
	f, err := os.OpenFile(k.env(), os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, werr := f.Write(out.Bytes())
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// rerunRE is the alphabet of a recorded re-run (deploy/join.sh::persist_kit_update writes it on these
// characters, kit_update.sh::RERUN_RE refuses any other): no quote, no $, no ; & | < > ( ) or backquote,
// so that a shell reads the line back as the words it holds.
var rerunRE = regexp.MustCompile(`^[A-Za-z0-9 :/._~%?=+@,-]+$`)

// planNameRE is kit_update.sh::PLAN_NAME_RE.
var planNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// rerun is the recorded join, checked as kit_update.sh checks it.
type rerun struct {
	Line    string
	OwnNode bool
	Role    string // miner | validator: the last of --miner and --validator, miner without either (deploy/join.sh)
	Note    string // said when --judge or --no-judge was dropped
}

func readRerun(k *kit) (*rerun, *refusal) {
	line := k.val("DENDRA_KIT_RERUN")
	if line == "" {
		return nil, refuse("rerun", "no recorded re-run in %s (DENDRA_KIT_RERUN): the kit was set up by a join.sh older than this tool, or the line was not written. Run deploy/join.sh once by hand, with your options; it records the re-run.", k.env())
	}
	if !rerunRE.MatchString(line) {
		return nil, refuse("rerun", "the recorded re-run holds a character this tool does not hand to a shell (allowed: letters, digits, space and : / . _ ~ %% ? = + @ , -). Re-run deploy/join.sh by hand.")
	}
	if !strings.Contains(line, " deploy/join.sh") && !strings.Contains(line, "/deploy/join.sh") {
		return nil, refuse("rerun", "the recorded re-run does not run deploy/join.sh: %s", line)
	}
	if strings.Contains(" "+line+" ", " --accept-new-signers ") {
		return nil, refuse("rerun", "the recorded re-run carries --accept-new-signers, a gesture of one run that is never replayed: replayed by the automatic update it would accept every change of docker/RELEASE_SIGNERS without an operator reading the fingerprints. Re-run deploy/join.sh by hand without that option; it records the re-run again.")
	}
	r := &rerun{Line: line, OwnNode: true, Role: "miner"}
	var kept []string
	for _, w := range strings.Fields(line) {
		if w != "--judge" && w != "--no-judge" {
			kept = append(kept, w)
		}
	}
	if clean := strings.Join(kept, " "); clean != line {
		r.Note = "[kit-update] note: the recorded re-run carried --judge or --no-judge, written by a join.sh older than this tool; it is replayed without them. The judge seat is read from the kit's .env (DENDRA_NO_JUDGE, DENDRA_MINER_JUDGE), so judge.sh on and off hold across updates."
		r.Line = clean
	}
	for _, w := range strings.Fields(r.Line) {
		switch w {
		case "--own-node":
			r.OwnNode = true
		case "--remote-rpc", "--no-node":
			r.OwnNode = false
		case "--validator":
			r.Role = "validator"
		case "--miner":
			r.Role = "miner"
		}
	}
	return r, nil
}

// marker is the file .kit-update.pending: written before the checkout, removed once the update is done
// or undone. A marker that names an upgrade plan is node_upgrade_watch.sh's.
type marker map[string]string

func readMarker(path string) (marker, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	return recordValues(strings.ReplaceAll(string(b), "\r", "")), true
}

// The first entry wins. In signed files, only a line ending may lose a carriage return.
func recordValues(text string) map[string]string {
	values := map[string]string{}
	for line := range strings.SplitSeq(text, "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			if _, seen := values[key]; !seen {
				values[key] = strings.TrimSuffix(value, "\r")
			}
		}
	}
	return values
}

// writeMarker writes the marker as kit_update.sh does, field for field and in that order.
func writeMarker(path string, m [][2]string) error {
	var b strings.Builder
	for _, kv := range m {
		fmt.Fprintf(&b, "%s=%s\n", kv[0], kv[1])
	}
	return os.WriteFile(path, []byte(b.String()), 0o666)
}

// The first line holds the gate. Later lines may contain comments.
func gate(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	line = strings.Trim(strings.TrimSuffix(line, "\r"), " \t")
	if _, err := strconv.ParseUint(line, 10, 63); err != nil {
		return ""
	}
	return line
}

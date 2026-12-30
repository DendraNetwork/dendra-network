// Command generate refreshes the standalone readers shipped without the miner source.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
)

func main() {
	write := flag.Bool("write", false, "replace the generated rows")
	flag.Parse()
	if err := generate("../../../../..", *write, workmodel.Entries()); err != nil {
		panic(err)
	}
}

func generate(root string, write bool, entries []workmodel.Entry) error {
	var pins, manifests, indices, names, search, info, ladder, budget, genesis, thresholds, probeNames []string
	var ids, successors []string
	for _, e := range entries {
		ids = append(ids, regexp.QuoteMeta(e.ID))
		pin := e.ID + " " + e.Tag + " " + e.SHA
		if e.Tier != 0 {
			pins = append(pins, pin)
		} else {
			successors = append(successors, "        "+pin+"\n")
		}
		manifests = append(manifests, e.Tag+" "+strings.Join(e.Manifest, " "))
		indices = append(indices, e.Tag+" "+e.Index)
		names = append(names, e.ID+"|"+e.Name)
		search = append(search, fmt.Sprintf(`    {"model": %q, "measure": %q}`, e.ID, e.Measure))
		info = append(info, fmt.Sprintf("    %s) printf '%%s\\n' '%s|%d|%t' ;;", e.ID, e.Name, e.Disk, *e.Small))
		if e.Tier > 0 {
			thresholds = append(thresholds, fmt.Sprintf("%d %s", e.Threshold, e.ID))
			ladder = append(ladder, fmt.Sprintf("%d|%d|%s", e.Tier, e.Threshold, e.Tag))
			budget = append(budget, fmt.Sprintf("%d|%d|%d", e.Tier, e.Weights, e.Need))
			genesis = append(genesis, fmt.Sprintf("%d|%s|%s|%s|%s|%s", e.Tier, e.ID, e.Repo, e.Revision, e.File, e.SHA))
			probeNames = append(probeNames, fmt.Sprintf("%d|%s", e.Tier, e.Name))
		}
	}
	// The offline tables have one representative per memory threshold.
	for _, rows := range [][]string{thresholds, ladder, budget, genesis, probeNames} {
		slices.Reverse(rows)
	}
	minimum := entries[0]
	for _, e := range entries {
		if e.Threshold < minimum.Threshold {
			minimum = e
		}
	}
	files := map[string]map[string]string{
		"chain/cmd/dendra-miner/search_models.json": {`(?s)\A.*\z`: "{\n  \"models\": [\n" + strings.Join(search, ",\n") + "\n  ]\n}\n"},
		"deploy/mainnet-miner/hardware-policy.sh": {
			`(?s)<<'MODELS'\n.*?\nMODELS`:        "<<'MODELS'\n" + strings.Join(thresholds, "\n") + "\nMODELS",
			`(?m)^kit_smallest_need_mb\(\).*\}$`: fmt.Sprintf("kit_smallest_need_mb(){ printf '%d\\n'; }", minimum.Need),
			`(?m)^kit_smallest_card_mb\(\).*\}$`: fmt.Sprintf("kit_smallest_card_mb(){ printf '%d\\n'; }", minimum.Threshold),
			`(?s)kit_model_info\(\)\{.*?\n\}`:    "kit_model_info(){\n  case \"$1\" in\n" + strings.Join(info, "\n") + "\n    *) return 1 ;;\n  esac\n}",
		},
		"deploy/hiveos/dendra/h-run.sh": {`(?m)^card_reading=.*$`: "card_reading='GPU-[0-9a-f-]+:(" + strings.Join(ids, "|") + "|unsupported|unread)'"},
		"deploy/mainnet-miner/docker-compose.yml": {
			`(?s)<<PINS\n.*?\n        PINS`:   "<<PINS\n        $$DENDRA_MODEL_PINS\n" + strings.Join(successors, "") + "        PINS",
			`(?s)<<NAMES\n.*?\n        NAMES`: "<<NAMES\n        " + strings.Join(names, "\n        ") + "\n        NAMES",
		},
		"deploy/hw_probe.sh": {},
	}
	for name, rows := range map[string][]string{"PINS": pins, "MANIFESTS": manifests, "INDEX_PINS": indices} {
		header := "      DENDRA_MODEL_" + name + ": |\n"
		files["deploy/mainnet-miner/docker-compose.yml"][regexp.QuoteMeta(header)+`(        [^\n]+\n)+`] = header + "        " + strings.Join(rows, "\n        ") + "\n"
	}
	for name, rows := range map[string][]string{"LADDER": append(ladder, "0|0|"), "MODEL_BUDGET": budget, "GENESIS_MODELS": genesis, "MODEL_NAMES": probeNames} {
		files["deploy/hw_probe.sh"][`(?ms)^`+name+`="\n.*?\n"`] = name + "=\"\n" + strings.Join(rows, "\n") + "\n\""
	}
	for path, fields := range files {
		path = filepath.Join(root, path)
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(raw)
		for pattern, value := range fields {
			re := regexp.MustCompile(pattern)
			if len(re.FindAllStringIndex(text, -1)) != 1 {
				return fmt.Errorf("%s: expected one table matching %s", path, pattern)
			}
			text = re.ReplaceAllStringFunc(text, func(string) string { return value })
		}
		if text != string(raw) {
			if !write {
				return fmt.Errorf("%s differs from catalog.json, run go generate ./cmd/dendra-miner/internal/workmodel", path)
			}
			if err := os.WriteFile(path, []byte(text), 0644); err != nil {
				return err
			}
		}
	}
	return nil
}

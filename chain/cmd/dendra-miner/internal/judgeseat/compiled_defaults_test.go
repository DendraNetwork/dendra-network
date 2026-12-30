package judgeseat

import (
	"os"
	"regexp"
	"strconv"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// A judge parameter at 0 selects a value compiled into the chain. The kit applies the same rule with copies.
func TestCompiledJudgeDefaultsMatchTheChain(t *testing.T) {
	read := func(path, name string) uint64 {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		found := regexp.MustCompile(`(?m)^(?:const |\t)`+name+`\s*= (?:uint64\()?([0-9]+)\)?$`).FindAllSubmatch(src, -1)
		if len(found) != 1 {
			t.Fatalf("%s declares %s %d times, want 1", path, name, len(found))
		}
		n, err := strconv.ParseUint(string(found[0][1]), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	chain := read("../../../../x/jobs/keeper/judge.go", "judgeMissedDrawsMax")
	if health := read("../selftest/checks_health.go", "judgeMissedDrawsMaxCompiled"); MissedDrawsMaxCompiled != chain || health != chain {
		t.Errorf("missed draws: the chain allows %d, the seat %d, the self-test %d", chain, MissedDrawsMaxCompiled, health)
	}
	if JurorFreshnessBlocksCompiled != types.CompiledJurorFreshnessBlocks {
		t.Errorf("verdict window: the chain has %d blocks, the seat %d", types.CompiledJurorFreshnessBlocks, JurorFreshnessBlocksCompiled)
	}
}

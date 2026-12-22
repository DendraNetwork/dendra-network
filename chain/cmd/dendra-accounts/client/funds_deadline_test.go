package main

import (
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"
)

// TestFundsDeadlineFitsHostStep reads the host step that runs --check-funds
// (dendra_host.sh::update_service in workload_exception.sh) and keeps the check's
// own deadline long enough for a slow node (the funding read took 0.04 s on mainnet
// on 2026-12-20, H73) and short enough to end before the host step kills it.
func TestFundsDeadlineFitsHostStep(t *testing.T) {
	src, err := os.ReadFile("../../../../dendra/ops/hote/mainnet-host/workload_exception.sh")
	if err != nil {
		// The public mirror publishes none of the private host scripts: the host step is not in that tree, so there
		// is nothing to measure. Only the private tree holds prototype/ (TestCapacityServerReadsJudgeBackend reads
		// the same split), and that tree must read the step.
		if _, serr := os.Stat("../../../../prototype"); serr != nil {
			t.Skip("this tree carries no private host scripts: the host step is measured in the private tree")
		}
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^update_service\(\)\{\n  local seconds=([0-9]+)\n`).FindSubmatch(src)
	if m == nil {
		t.Fatal("update_service no longer declares its step timeout")
	}
	step, _ := strconv.Atoi(string(m[1]))
	if fundsDeadline < 120*time.Second {
		t.Fatalf("funds deadline %s leaves no margin for a slow node", fundsDeadline)
	}
	if fundsDeadline+20*time.Second > time.Duration(step)*time.Second {
		t.Fatalf("funds deadline %s does not end 20 s before the %d s host step", fundsDeadline, step)
	}
}

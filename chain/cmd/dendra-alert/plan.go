package main

import (
	"encoding/json"
	"fmt"
	"os"
)

const setUpgradeInfo = "DENDRA_ALERT_UPGRADE_INFO"

// A stop the owner planned is not a failure. The upgrade plan the owner wrote down (DENDRA_ALERT_PLAN_HEIGHT)
// makes the node stop at the block before the plan height: the last block committed is plan-1, and the
// chain stands there until the new binary starts. The checks that depend on the chain moving stay quiet
// for that stop, and for that stop alone: the last height seen must be exactly plan-1, so that the setting never
// outlives the upgrade (once the chain has passed it, the stop is over), and the stop counts as planned
// for DENDRA_ALERT_PLAN_GRACE_H hours only from the moment that height was first seen, so that a node that never
// restarts is read as a failure.
//
// The height is the last one the blocks check saw, kept in state.json, not one read in this pass: at the stop the
// node process has usually exited, its RPC no longer answers, and a rule that wanted a fresh read would excuse
// nothing at the very moment it is needed. The grace delay bounds that reliance on an old reading.

// chainView is the last height the blocks check saw. read is false when it never saw one: with no height at all,
// nothing is known about a stop, and nothing is excused.
type chainView struct {
	read    bool
	height  int64
	movedAt int64 // unix seconds at which the height was first seen at this value
}

// viewOf takes the last height seen and the time it was first seen from the state. It is called after the blocks
// check of the pass, which updates the state when the node answers and leaves it as it was when it does not.
func viewOf(st *alertState) chainView {
	return chainView{read: st.Blocks.Seen, height: st.Blocks.Height, movedAt: st.Blocks.MovedAt}
}

// stopPlanned tells whether the chain stands still at the block before the plan height, within the grace
// delay, and says so in words that go to a note. It never excuses a chain whose height was never seen.
func (a *app) stopPlanned(v chainView) (bool, string) {
	plan := a.cfg.planHeight
	if plan == 0 || !v.read || v.height != plan-1 {
		return false, ""
	}
	if age := a.now().Unix() - v.movedAt; age < 0 || age >= int64(a.cfg.planGraceH)*3600 {
		return false, ""
	}
	return true, fmt.Sprintf("planned stop: the chain stands at height %d, the block before the plan height %d (counted as planned for %d h)",
		v.height, plan, a.cfg.planGraceH)
}

// Between two five-minute polls the node can reach the upgrade and exit.
// Its upgrade module writes the exact halt height to disk before exiting.
// This evidence applies only while RPC is down, for the same bounded grace.
func (a *app) haltView(st *alertState, rpcDown bool) chainView {
	v := viewOf(st)
	if !rpcDown || !a.cfg.mainnet || a.cfg.upgradeInfo == "" || a.cfg.planHeight == 0 || !v.read || v.height >= a.cfg.planHeight {
		return v
	}
	f, err := os.Open(a.cfg.upgradeInfo)
	if err != nil {
		return v
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return v
	}
	var marker struct {
		Name   string
		Height int64
	}
	if err := json.NewDecoder(f).Decode(&marker); err != nil || marker.Name == "" || marker.Height != a.cfg.planHeight {
		return v
	}
	return chainView{read: true, height: marker.Height - 1, movedAt: info.ModTime().Unix()}
}

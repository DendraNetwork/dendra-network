package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
)

const (
	setUpgradeInfo = "DENDRA_ALERT_UPGRADE_INFO"
	setPlanName    = "DENDRA_ALERT_PLAN_NAME"
)

// chainView is the last height the blocks check saw. read is false when it never saw one: with no height at all,
// nothing is known about a stop, and nothing is excused.
type chainView struct {
	read          bool
	confirmedHalt bool
	height        int64
	movedAt       int64 // unix seconds at which the height was first seen at this value
}

// viewOf takes the last height seen and the time it was first seen from the state. It is called after the blocks
// check of the pass, which updates the state when the node answers and leaves it as it was when it does not.
func viewOf(st *alertState) chainView {
	return chainView{read: st.Blocks.Seen, height: st.Blocks.Height, movedAt: st.Blocks.MovedAt}
}

// CometBFT reports the plan height in /status while the application still has the preceding block.
// The watch uses its last observed height so it can also recognize the halt when RPC goes away.
func (a *app) stopPlanned(v chainView) (bool, string) {
	plan := a.cfg.planHeight
	if plan == 0 || !v.read || v.height != plan || (a.cfg.upgradeInfo != "" && !v.confirmedHalt) {
		return false, ""
	}
	if !a.withinPlanGrace(v.movedAt) {
		return false, ""
	}
	return true, fmt.Sprintf("planned stop: the node reports plan height %d (counted as planned for %d h)",
		plan, a.cfg.planGraceH)
}

func (a *app) withinPlanGrace(at int64) bool {
	age := a.now().Unix() - at
	return age >= 0 && age < int64(a.cfg.planGraceH)*3600
}

// The validator can halt between polls while the access node is still catching up.
// Anchor grace to the earliest observed halt, even if a restart rewrites the marker.
func (a *app) haltView(st *alertState) chainView {
	v := viewOf(st)
	plan := a.cfg.planHeight
	if !a.cfg.mainnet || plan == 0 || !v.read || v.height > plan {
		st.Halt = nil
		return v
	}
	if a.cfg.upgradeInfo == "" {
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
	dec := json.NewDecoder(f)
	if err := dec.Decode(&marker); err != nil || dec.Decode(&struct{}{}) != io.EOF ||
		marker.Name == "" || marker.Height != plan ||
		(a.cfg.planName != "" && marker.Name != a.cfg.planName) {
		return v
	}
	at := info.ModTime().Unix()
	if at <= 0 || at > a.now().Unix() {
		return v
	}
	if v.height == plan {
		at = min(at, v.movedAt)
	}
	if st.Halt != nil && st.Halt.Height == plan-1 && st.Halt.MovedAt > 0 {
		at = min(at, st.Halt.MovedAt)
	}
	// The saved halt height is the application's committed boundary.
	st.Halt = &blockState{Seen: true, Height: plan - 1, MovedAt: at}
	return chainView{read: true, confirmedHalt: true, height: plan, movedAt: at}
}

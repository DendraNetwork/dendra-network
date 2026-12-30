package workmodel

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"time"
)

// ErrRegistry says that the registry, and not the card, left the kit without a model.
var ErrRegistry = errors.New("the registry did not confirm a work model for this card, check that the node answers and run this command again")

// Schedule is the only input from the node. It carries no engine names,
// download locations or memory limits.
type Schedule struct {
	Height int64
	Models []Registration
}

type Registration struct {
	ID, SHA, Replaces         string
	Activate, Sunset, Revoked int64
}

// A successor can require more or less free memory than its predecessor.
// A missing registration for the current choice is not a reason to downgrade.
func (s Schedule) fitted(total, free int64, previous string) string {
	var best Entry
	confirmed := previous == ""
	for _, r := range s.Models {
		e := Lookup(r.ID)
		if e.ID == "" || e.SHA != r.SHA || r.Activate < 1 || r.Activate > s.Height || r.Revoked != 0 || r.Sunset != 0 && r.Sunset <= s.Height {
			continue
		}
		if e.Class == Lookup(previous).Class {
			confirmed = true
		}
		if e.Threshold <= total && e.Need <= free && e.Threshold > best.Threshold {
			best = e
		}
	}
	if best.ID == "" || !confirmed && best.Threshold < Lookup(previous).Threshold {
		return previous
	}
	return best.ID
}

// choose requires one unambiguous successor. A missing sunset is not
// permission to move the entire installed fleet at activation.
func (s Schedule) choose(base, installed, identity string, free int64) (string, string, bool) {
	class := Lookup(base).Class
	if s.Height < 1 || class == 0 || installed != "" && Lookup(installed).ID == "" {
		return "", "", false
	}
	live := map[string]Registration{}
	future := map[string]string{}
	seen := map[string]bool{}
	for _, r := range s.Models {
		e := Lookup(r.ID)
		if e.Class != class {
			continue
		}
		if seen[r.ID] || r.Activate < 1 || r.Revoked < 0 || r.Sunset != 0 && r.Sunset <= r.Activate || r.Replaces == r.ID || e.SHA != r.SHA {
			return "", "", false
		}
		seen[r.ID] = true
		if r.Revoked != 0 || r.Sunset != 0 && s.Height >= r.Sunset || free < e.Need {
			continue
		}
		if s.Height < r.Activate {
			if r.ID == installed {
				return "", "", false
			}
			if future[r.Replaces] != "" {
				return "", "", false
			}
			future[r.Replaces] = r.ID
			continue
		}
		live[r.ID] = r
	}
	// An older node can omit a successor the miner is already serving.
	if Lookup(installed).Class == class && !seen[installed] {
		return "", "", false
	}
	var winner string
	for id := range live {
		replaced := false
		for _, r := range live {
			if r.Replaces == id {
				replaced = true
			}
		}
		if !replaced {
			if winner != "" {
				return "", "", false
			}
			winner = id
		}
	}
	if winner == "" {
		return "", "", false
	}
	next := live[winner]
	if prev, ok := live[installed]; ok && installed != winner {
		if next.Replaces != installed || next.Activate <= prev.Activate {
			return "", "", false
		}
		if prev.Sunset == 0 {
			return installed, winner, true
		}
		width := (prev.Sunset-next.Activate)/3*2 + (prev.Sunset-next.Activate)%3*2/3
		sum := sha256.Sum256([]byte(identity + "\n" + winner))
		if width > 0 && s.Height-next.Activate < int64(binary.BigEndian.Uint64(sum[:8])%uint64(width)) {
			return installed, winner, true
		}
	}
	return winner, future[winner], true
}

// Rollout keeps the installed id until model initialization verifies the candidate.
type Rollout struct {
	Schedule         Schedule
	Installed, Ready string
	Preview          bool
	cold             bool
}

func (plan Rollout) UpdateBudget(dir string, r io.Reader, first bool, now time.Time, small string) (Decision, error) {
	return updateBudget(dir, r, first, now, small, &plan)
}

// UpdateCold selects the receipt at pod startup. The pod runs model-init
// before starting the only miner on this volume.
func UpdateCold(dir string, r io.Reader, now time.Time, s Schedule, installed string) (Decision, error) {
	var retained string
	if small(installed) {
		retained = installed
	}
	return updateBudget(dir, r, installed == "", now, retained, &Rollout{Schedule: s, Installed: installed, cold: true})
}

func (b budget) finish(dir, previous string, plan *Rollout, changed bool) (Decision, error) {
	d := b.decision()
	before := b.Selected
	if plan != nil && (d.State == "decided" || d.State == "too small") {
		free := b.available()
		base := plan.Schedule.fitted(b.Total, free, d.Model)
		id, fetch, ok := plan.Schedule.choose(base, plan.Installed, b.Cards, free)
		if !ok && d.State == "too small" {
			return d, saveBudget(dir, b, previous)
		}
		if !ok {
			installed := Lookup(plan.Installed)
			if installed.ID == "" {
				return Decision{}, ErrRegistry
			}
			return Decision{State: "decided", Model: plan.Installed, Warning: "The registry did not confirm a work model for this card, so the kit keeps " + installed.Name + ". Check that the node answers. The next kit update looks again."}, nil
		}
		if !plan.cold && plan.Installed != "" && plan.Installed != id && plan.Ready != id {
			return Decision{State: "decided", Model: plan.Installed, Fetch: id}, nil
		}
		if plan.Preview && id != plan.Installed {
			return Decision{State: "decided", Model: id}, nil
		}
		if !plan.cold && id == plan.Installed && fetch != plan.Ready {
			d.Fetch = fetch
		}
		b.Selected = ""
		d.State, d.Model = "decided", id
		d.Pressure = Lookup(id).Threshold < Lookup(modelFor(b.Total)).Threshold
		if b.physicalDecision().Model != id {
			b.Selected = id
		}
	}
	if !changed && before == b.Selected {
		return d, nil
	}
	return d, saveBudget(dir, b, previous)
}

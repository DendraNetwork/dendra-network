// Package workmodel applies the mainnet card policy to one miner identity.
package workmodel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// classes are the card classes of the genesis models: the card memory that reaches the class (mb) and the memory the
// model of the class asks of a card that is free (need, the budget of the model: its weights, its KV cache, the
// embedder and the engine's load overhead, deploy/hw_probe.sh::MODEL_BUDGET, held to it by a test).
var classes = []struct {
	mb   int64
	id   string
	need int64
}{
	{48170, "text-48gb", 30075},
	{32113, "text-32gb", 23639},
	{24085, "text-24gb", 18172},
	{12043, "text-12gb", 9000},
	{8029, "text-8gb", 6977},
}

func modelFor(mb int64) string {
	for _, c := range classes {
		if mb >= c.mb {
			return c.id
		}
	}
	return ""
}

const (
	Directory = "/data/hw"
	cacheFile = "card-memory.json"
	// The reader runs every five minutes. Three missed rounds expire the inventory.
	inventoryAge = 15 * time.Minute
	// Keep a physical card's last total through one missed daily check.
	memoryAge = 48 * time.Hour
)

var fingerprint = regexp.MustCompile("^[0-9a-f]{64}$")

type observation struct {
	MB int64
	At int64
}
type detailCard struct {
	Fingerprint string `json:"fingerprint"`
	MB          *int64 `json:"memory_total_mb"`
}
type snapshot struct {
	Digest        string
	Memory        map[string]observation
	Inventory     []string
	InventoryAt   int64
	SeenInventory bool `json:",omitempty"`
}

func readFile(dir, name string) []byte {
	const limit = 128 << 10
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(b) > limit {
		return nil
	}
	return b
}
func digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func fresh(at, now int64, age time.Duration) bool {
	return at > 0 && at <= now && now-at <= int64(age/time.Second)
}
func freshInventory(at, now int64) bool {
	return at > 0 && at <= now && now-at < int64(inventoryAge/time.Second)
}
func validMB(mb int64) bool { return mb > 0 && mb <= 9999999 } // The shell reader accepts at most seven digits.

// Record binds the reader's inventory to its memory observations. Never import a total from an existing detail.
func Record(dir string, d hw.Detail) error {
	var old snapshot
	_ = json.Unmarshal(readFile(dir, cacheFile), &old)
	s := snapshot{Digest: digest(d.JSON()), Memory: map[string]observation{}, SeenInventory: old.SeenInventory || old.InventoryAt > 0}
	// Keep good totals across a failed inventory. Read only uses currently listed fingerprints.
	for fp, o := range old.Memory {
		if fresh(o.At, d.At, memoryAge) && validMB(o.MB) && fingerprint.MatchString(fp) {
			s.Memory[fp] = o
		}
	}
	if d.CardsReason == "wrong_card" {
		s.SeenInventory = true
	}
	if d.CardsState == "read" && len(d.Cards) <= 64 {
		s.SeenInventory = true
		s.InventoryAt = d.At
		for _, c := range d.Cards {
			s.Inventory = append(s.Inventory, c.Fingerprint)
		}
	} else if d.CardsState == "not_read" && (d.CardsReason == "timeout" || d.CardsReason == "unreadable" || d.CardsReason == "no_driver" || d.CardsReason == "no_toolkit") && freshInventory(old.InventoryAt, d.At) {
		s.InventoryAt, s.Inventory = old.InventoryAt, old.Inventory
	}
	for _, c := range d.Cards {
		if mb := c.Numbers["memory_total_mb"]; mb != nil && validMB(*mb) {
			s.Memory[c.Fingerprint] = observation{*mb, d.At}
		}
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return wire.PrivateWrite(filepath.Join(dir, cacheFile), raw)
}

type Decision struct {
	State, Model string
	Pressure     bool
	missing      bool
	cached       bool
	neverRead    bool
	ceiling      int64
	available    int64
	expected     string
}

// physical returns the smallest card class and a digest of the selected fingerprints.
func physical(dir, slot string, now time.Time, prior ...string) (Decision, string) {
	unread := Decision{State: "unread"}
	b := readFile(dir, hw.DetailName)
	var d struct {
		Schema int
		At     int64
		State  string `json:"cards_state"`
		Reason string `json:"cards_reason"`
		Cards  []detailCard
	}
	var s snapshot
	if len(b) == 0 {
		_, detailErr := os.Lstat(filepath.Join(dir, hw.DetailName))
		_, cacheErr := os.Lstat(filepath.Join(dir, cacheFile))
		unread.neverRead = os.IsNotExist(detailErr) && os.IsNotExist(cacheErr)
		return unread, ""
	}
	if json.Unmarshal(b, &d) != nil || d.Schema != hw.Schema || json.Unmarshal(readFile(dir, cacheFile), &s) != nil || s.Digest != digest(b) {
		return unread, ""
	}
	unread.neverRead = !s.SeenInventory && s.InventoryAt == 0 && len(s.Memory) == 0 && d.State == "not_read" &&
		(d.Reason == "timeout" || d.Reason == "no_driver" || d.Reason == "unreadable" || d.Reason == "no_toolkit")
	if !freshInventory(d.At, now.Unix()) {
		return unread, ""
	}
	cached := d.State == "not_read"
	if d.State == "not_read" && d.Reason != "wrong_card" && freshInventory(s.InventoryAt, now.Unix()) && len(d.Cards) == 0 {
		for _, fp := range s.Inventory {
			d.Cards = append(d.Cards, detailCard{Fingerprint: fp})
		}
		if len(d.Cards) > 0 {
			d.State = "read"
		}
	}
	if d.State != "read" || len(d.Cards) == 0 || len(d.Cards) > 64 {
		unread.missing = d.Reason == "wrong_card" || (d.State == "read" && len(d.Cards) == 0)
		return unread, ""
	}
	seen := map[string]bool{}
	// A second card does not change the card that supplied a single-card budget.
	selected := ""
	if slot != "" {
		selected = hw.Fingerprint(slot)
	} else if len(prior) == 1 && len(d.Cards) > 1 {
		for _, c := range d.Cards {
			if digest([]byte(c.Fingerprint)) == prior[0] {
				selected = c.Fingerprint
			}
		}
	}
	partial := false
	var smallest int64
	for _, c := range d.Cards {
		if !fingerprint.MatchString(c.Fingerprint) || seen[c.Fingerprint] {
			return unread, ""
		}
		seen[c.Fingerprint] = true
		if selected != "" && c.Fingerprint != selected {
			continue
		}
		o := s.Memory[c.Fingerprint]
		if c.MB != nil && *c.MB != 0 {
			if !validMB(*c.MB) || *c.MB != o.MB || o.At != d.At {
				return unread, ""
			}
			o.MB = *c.MB
		}
		if c.MB == nil || *c.MB == 0 {
			cached = true
		}
		if !fresh(o.At, now.Unix(), memoryAge) || !validMB(o.MB) {
			partial = true
			continue
		}
		if smallest == 0 || o.MB < smallest {
			smallest = o.MB
		}
	}
	if slot != "" && !seen[hw.Fingerprint(slot)] {
		unread.missing = true
		return unread, ""
	}
	if smallest > 0 && modelFor(smallest) == "" {
		return Decision{State: "too small", ceiling: smallest}, ""
	}
	ids := cardSet(seen, slot)
	if selected != "" {
		ids = digest([]byte(selected))
	}
	if partial || smallest == 0 {
		unread.ceiling = smallest
		return unread, ids
	}
	return Decision{State: "decided", Model: modelFor(smallest), cached: cached, ceiling: smallest}, ids
}

// repair measures the card again: the update does it on every run by hand.
func repair() string { return hostcmd.Update("") }

// ownClass names the class of a card larger than the smallest one and the memory that class needs, so that a
// refused card knows what to free to get its class back, not only what to free to work at all.
func ownClass(ceiling int64) string {
	for _, c := range classes[:len(classes)-1] {
		if ceiling >= c.mb {
			return fmt.Sprintf(" This card belongs to %s, which needs %d MiB. Free that much to get it back.", c.id, c.need)
		}
	}
	return ""
}

func (d Decision) Notice() string {
	if !d.Pressure {
		return ""
	}
	if d.available < 0 || d.ceiling == 0 {
		return "The kit could not read available card memory. Check the driver with nvidia-smi, then run " + repair() + " and check the selected model."
	}
	if d.Model == "" {
		minimum := classes[len(classes)-1]
		return fmt.Sprintf("The card has %d MiB available. %s needs %d MiB. Other uses account for at least %d MiB, often a browser, a game or the desktop. Close other programs and run %s to measure again right away. Look for %s.%s",
			d.available, minimum.id, minimum.need, d.ceiling-d.available, repair(), minimum.id, ownClass(d.ceiling))
	}
	for _, c := range classes {
		if d.ceiling >= c.mb {
			return fmt.Sprintf("The kit chose %s with %d MiB available. %s needs %d MiB. Close games or other programs and run %s. Check the model after two daily readings.", d.Model, d.available, c.id, c.need, repair())
		}
	}
	return ""
}

func (d Decision) Refusal(configured, initializer string) string {
	fix := "run " + repair() + " and check that both models match"
	switch d.State {
	case "decided":
		if configured == d.Model && initializer == d.Model {
			return ""
		}
		return modelMismatch(d.Model, configured, initializer, fix)
	case "too small":
		if d.Pressure {
			return d.Notice()
		}
		return fmt.Sprintf("This card has %d MiB total. Work needs at least %d MiB. Check the selected card with nvidia-smi, install a supported card and run %s. Check that a model is selected.", d.ceiling, classes[len(classes)-1].mb, repair())
	default:
		if !d.missing && d.expected != "" && (configured != d.expected || initializer != d.expected) {
			return modelMismatch(d.expected, configured, initializer, fix)
		}
		if !d.missing && configured == initializer && (configured == "text-8gb" || (configured == "text-12gb" && (d.ceiling == 0 || modelFor(d.ceiling) != "text-8gb"))) {
			return ""
		}
		return "The kit could not verify this card's memory for the work model. The driver may still be starting. Check nvidia-smi, then run " + repair() + " and check the selected model."
	}
}

func modelMismatch(want, configured, initializer, fix string) string {
	// Only echo class names from the policy, never arbitrary settings.
	name := func(id string) string {
		for _, c := range classes {
			if id == c.id {
				return id
			}
		}
		return "unknown"
	}
	return fmt.Sprintf("The kit chose %s for this card. The miner has %s and the loader has %s. An interrupted update or a manual change can cause this. From the kit folder, %s.", want, name(configured), name(initializer), fix)
}

package workmodel

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const pullFile = "work-model.pull"

var uuidPattern = regexp.MustCompile(`^GPU-[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func cardSet(cards map[string]bool, slot string) string {
	var ids []string
	for fp := range cards {
		if slot == "" || hw.Fingerprint(slot) == fp {
			ids = append(ids, fp)
		}
	}
	slices.Sort(ids)
	return digest([]byte(strings.Join(ids, ",")))
}

// Available memory is sampled only by the installer and updater. The active limit can only narrow the physical class.
type sample struct {
	Available int64
	At        int64
}
type budget struct {
	Cards    string
	Total    int64
	Retained string `json:",omitempty"`
	// Raise marks a refusal cleared into a class below the card's own. One reading later the same day may lift it.
	Raise                     bool `json:",omitempty"`
	Confirmed, Previous, Last sample
}

func fitted(total, available int64) string {
	for _, c := range classes {
		if total >= c.mb && (available < 0 || available >= c.need) {
			return c.id
		}
	}
	return ""
}

func (b budget) decision() Decision {
	if b.Confirmed.At == 0 {
		return Decision{State: "unread", missing: true}
	}
	model := fitted(b.Total, b.Confirmed.Available)
	if model == "" {
		return Decision{State: "too small", Pressure: true, ceiling: b.Total, available: b.Last.Available}
	}
	return Decision{State: "decided", Model: model, Pressure: model != modelFor(b.Total), ceiling: b.Total, available: b.Confirmed.Available}
}

// classRank orders the classes from none (0) to the largest.
func classRank(id string) int {
	for i, c := range classes {
		if c.id == id {
			return len(classes) - i
		}
	}
	return 0
}

func consecutive(a, b sample) bool {
	// Daily cron can move by an hour at a clock change. Two runs around midnight are one observation.
	return a.At > 0 && b.At/86400 == a.At/86400+1 && b.At-a.At >= 20*3600
}
func (b budget) valid() bool {
	if !fingerprint.MatchString(b.Cards) || !validMB(b.Total) || modelFor(b.Total) == "" {
		return false
	}
	for _, s := range []sample{b.Last, b.Confirmed, b.Previous} {
		if s.At < 0 || s.Available < -1 || s.Available > b.Total {
			return false
		}
	}
	if b.Previous.At > 0 && (!consecutive(b.Previous, b.Confirmed) || fitted(b.Total, b.Previous.Available) != fitted(b.Total, b.Confirmed.Available)) {
		return false
	}
	return b.Last.At > 0 && b.Last.At >= b.Confirmed.At
}
func (d Decision) pullName() string {
	if d.State == "unread" {
		return "unread"
	}
	if d.Model == "" {
		return "insufficient"
	}
	return d.Model
}

// The pull receipt selects one complete generation for the daemon and the initializer.
// Neither a changed receipt nor a changed sample can authorize another class on its own.
func readBudget(dir string) (b budget, generation, choice string, ok bool) {
	fields := strings.Fields(string(readFile(dir, pullFile)))
	if len(fields) != 3 || (fields[1] != "a" && fields[1] != "b") {
		return b, "", "", false
	}
	raw := readFile(dir, "work-memory-"+fields[1]+".json")
	ok = digest(raw) == fields[2] && json.Unmarshal(raw, &b) == nil && b.valid() && fields[0] == b.choice() && (b.Retained == "" || permitsLow(b.decision(), b.Retained))
	return b, fields[1], fields[0], ok
}

func (b budget) choice() string {
	if b.Retained != "" {
		return b.Retained
	}
	return b.decision().pullName()
}

func small(id string) bool { return id == "text-8gb" || id == "text-12gb" }
func permitsLow(d Decision, id string) bool {
	if !small(id) || d.State == "too small" || d.missing {
		return false
	}
	if d.State == "unread" {
		return d.Refusal(id, id) == ""
	}
	return d.Model != "text-8gb" || id == "text-8gb"
}

func fitsTotal(id string, total int64) bool {
	for _, c := range classes {
		if c.id == id {
			return total == 0 || total >= c.mb
		}
	}
	return false
}

func fitsAvailable(id string, available int64) bool {
	for _, c := range classes {
		if c.id == id {
			return available >= c.need
		}
	}
	return false
}

// A fresh numeric sample must support the installed class. Unknown samples
// never extend the time for which we trust an unread device.
func (b budget) verified(choice string, now time.Time) bool {
	for _, s := range []sample{b.Last, b.Confirmed} {
		if s.Available < 0 || !fresh(s.At, now.Unix(), 24*time.Hour) {
			continue
		}
		if fitsTotal(choice, b.Total) && fitsAvailable(choice, s.Available) {
			return true
		}
	}
	return false
}

func Read(dir, slot string, now time.Time) Decision {
	b, _, choice, ok := readBudget(dir)
	p, ids := physical(dir, slot, now, b.Cards)
	if p.State == "too small" {
		return p
	}
	if !ok || b.Last.At > now.Unix() || p.missing || ids != "" && ids != b.Cards || slot != "" && digest([]byte(hw.Fingerprint(slot))) != b.Cards {
		return Decision{State: "unread", missing: true}
	}
	if p.State != "decided" || p.cached {
		// With no free-memory reading, keep only the class in the installer's receipt, whatever the age of the last
		// numeric sample: one failed read never cuts work, and a larger class is never allowed here.
		// A reader that has seen a card must still confirm its identity within the inventory window.
		sameCard := ids == b.Cards || p.neverRead
		if (b.verified(choice, now) || sameCard) && fitsTotal(choice, b.Total) && fitsTotal(choice, p.ceiling) {
			return Decision{State: "decided", Model: choice, Pressure: b.decision().Pressure}
		}
		return Decision{State: "unread", missing: true}
	}
	if modelFor(b.Total) != p.Model {
		return Decision{State: "unread", missing: true}
	}
	d := b.decision()
	if small(choice) && choice != d.Model {
		d = Decision{State: "unread", expected: choice}
		if choice == "text-8gb" {
			d.ceiling = classes[len(classes)-1].mb
		}
	}
	return d
}

// UpdateBudget takes one line per card: driver UUID, total MiB, and free MiB plus
// this engine's resident memory. A question mark means attribution was unavailable.
func UpdateBudget(dir string, r io.Reader, first bool, now time.Time, installedSmall string) (Decision, error) {
	var zero Decision
	const limit = 16 << 10
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || len(raw) > limit {
		return zero, errors.New("card readings could not be read within their size limit")
	}
	b, previous, choice, ok := readBudget(dir)
	// Keep the verified class through a clock correction. Discard the sampling
	// interval so a future observation cannot confirm a class change today.
	if ok && b.Last.At > now.Unix() {
		b.Previous, b.Last = sample{}, sample{}
		if b.Confirmed.At > now.Unix() {
			b.Confirmed.At = 1
		}
	}
	type reading struct{ total, available int64 }
	cards := map[string]reading{}
	rows := bufio.NewScanner(bytes.NewReader(raw))
	for rows.Scan() {
		parts := strings.Fields(rows.Text())
		if len(parts) != 3 || !uuidPattern.MatchString(parts[0]) || len(cards) >= 64 {
			return zero, errors.New("invalid card reading")
		}
		fp := hw.Fingerprint(parts[0])
		if _, exists := cards[fp]; exists {
			return zero, errors.New("duplicate card reading")
		}
		r := reading{available: -1}
		if parts[1] != "?" {
			r.total, err = strconv.ParseInt(parts[1], 10, 64)
			if err != nil || !validMB(r.total) {
				return zero, errors.New("unread card total")
			}
		}
		if parts[2] != "?" {
			r.available, err = strconv.ParseInt(parts[2], 10, 64)
			if err != nil || r.total == 0 || r.available < 0 || r.available > r.total {
				return zero, errors.New("invalid available memory")
			}
		}
		cards[fp] = r
	}
	if err := rows.Err(); err != nil {
		return zero, err
	}
	// An unbound miner that verified one device keeps measuring that device after a hot addition.
	for fp, r := range cards {
		if ok && digest([]byte(fp)) == b.Cards {
			cards = map[string]reading{fp: r}
			break
		}
	}
	seen := map[string]bool{}
	total, available := int64(0), int64(-1)
	complete, unreadTotal := len(cards) > 0, len(cards) == 0
	for fp, r := range cards {
		seen[fp] = true
		if r.total == 0 {
			unreadTotal = true
		} else if total == 0 || r.total < total {
			total = r.total
		}
		// One engine for several cards loads the work model on the card with the most free memory. A program that fills
		// another card takes nothing from it.
		if r.available < 0 {
			complete = false
		} else {
			available = max(available, r.available)
		}
	}
	// Every model is chosen for the smallest card, so the budget counts no more free memory than that card has. A budget with
	// more than its total would not be read back.
	available = min(available, total)
	ids := cardSet(seen, "")
	if unreadTotal {
		if ok && (len(cards) == 0 || b.Cards == ids) && b.verified(choice, now) && fitsTotal(choice, total) {
			return Decision{State: "decided", Model: choice, Pressure: b.decision().Pressure}, nil
		}
		// Keep the installed configuration during a failed reading. It grants no
		// permission to serve and cannot replace a verified pull receipt.
		d := Decision{State: "unread", missing: true}
		if installedSmall != "" {
			if first || !small(installedSmall) || !fitsTotal(installedSmall, total) {
				return zero, errors.New("card total unavailable for the installed model")
			}
			d.Model = installedSmall
		}
		return d, nil
	}
	if modelFor(total) == "" {
		return zero, fmt.Errorf("no supported card: %d MiB total, need at least %d MiB. Check the selected cards with nvidia-smi -L and use a larger card", total, classes[len(classes)-1].mb)
	}
	if !ok || b.Cards != ids || b.Total != total {
		b = budget{Cards: ids, Total: total}
		_, err := os.Lstat(filepath.Join(dir, pullFile))
		if ok || os.IsNotExist(err) && len(readFile(dir, "work-memory-a.json")) == 0 && len(readFile(dir, "work-memory-b.json")) == 0 {
			b.Confirmed = sample{Available: -1, At: now.Unix()}
		} else {
			first = false
		}
	}
	// A refusal has no working model to protect. A fresh reading can clear
	// it immediately. Once accepted, only daily observations count again.
	retry := b.decision().State == "too small"
	sameDay := b.Last.At/86400 == now.Unix()/86400
	// After a refusal was cleared into a smaller class than the card's own, one fresh reading the same day
	// may lift it, once. A reading never lowers the class the same day.
	raise := ok && sameDay && b.Raise && complete && classRank(fitted(total, available)) > classRank(b.decision().Model)
	if ok && sameDay && !retry && !raise && choice == b.decision().pullName() {
		return b.decision(), nil
	}
	if !sameDay || retry || raise {
		if !complete {
			available = -1
		}
		current := sample{Available: available, At: now.Unix()}
		if !sameDay {
			b.Raise = false
		}
		if complete && raise {
			b.Previous, b.Confirmed, b.Raise = sample{}, current, false
		} else if complete && retry && fitted(total, available) != "" {
			b.Previous, b.Confirmed = sample{}, current
			b.Raise = fitted(total, available) != modelFor(total)
		} else if complete && ((first && b.Last.At == 0) || consecutive(b.Last, current) && b.Last.Available >= 0 && fitted(total, b.Last.Available) == fitted(total, available)) {
			b.Previous, b.Confirmed = b.Last, current
		}
		b.Last = current
	}
	b.Retained = ""
	return b.decision(), saveBudget(dir, b, previous)
}

func saveBudget(dir string, b budget, previous string) error {
	generation := "a"
	if previous == "a" {
		generation = "b"
	}
	data, err := json.Marshal(b)
	if err == nil {
		err = os.MkdirAll(dir, 0755)
	}
	if err == nil {
		err = wire.PrivateWrite(filepath.Join(dir, "work-memory-"+generation+".json"), data)
	}
	if err != nil {
		return fmt.Errorf("card memory history: %w", err)
	}
	receipt := fmt.Sprintf("%s\n%s %s\n", b.choice(), generation, digest(data))
	return wire.PrivateWrite(filepath.Join(dir, pullFile), []byte(receipt))
}

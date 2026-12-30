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
	Selected string `json:",omitempty"`
	Retained string `json:",omitempty"`
	// A kit predating the daily budget keeps its class until two readings agree.
	Installed bool `json:",omitempty"`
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
	d := b.physicalDecision()
	if b.Selected != "" && b.validSelection() {
		d.State, d.Model = "decided", b.Selected
		d.Pressure = Lookup(b.Selected).Threshold < Lookup(modelFor(b.Total)).Threshold
	}
	return d
}

func (b budget) available() int64 {
	if b.Confirmed.At != 0 {
		return b.Confirmed.Available
	}
	if b.Installed {
		return b.Last.Available
	}
	return -1
}

func (b budget) validSelection() bool {
	return b.Selected == "" || fitsTotal(b.Selected, b.Total) && fitsAvailable(b.Selected, b.available())
}

func (b budget) physicalDecision() Decision {
	if b.Confirmed.At == 0 && b.Installed {
		return Decision{State: "decided", Model: modelFor(b.Total), ceiling: b.Total}
	}
	if b.Confirmed.At == 0 && b.Last.Available < 0 {
		return Decision{State: "unknown", Pressure: true, ceiling: b.Total, available: -1}
	}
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
		if c.mb == Lookup(id).Threshold {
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
	if !b.validSelection() || !fingerprint.MatchString(b.Cards) || !validMB(b.Total) || modelFor(b.Total) == "" {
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
	if d.State == "unread" || d.State == "unknown" {
		return "unread"
	}
	if d.Model == "" {
		return "insufficient"
	}
	return d.Model
}

// A pull receipt selects a complete generation for both the installer and the daemon.
func readBudget(dir string) (b budget, generation, choice string, ok bool) {
	fields := strings.Fields(string(readFile(dir, pullFile)))
	if len(fields) != 3 || (fields[1] != "a" && fields[1] != "b") {
		return b, "", "", false
	}
	raw := readFile(dir, "work-memory-"+fields[1]+".json")
	ok = digest(raw) == fields[2] && json.Unmarshal(raw, &b) == nil && b.valid() && fields[0] == b.choice() && (b.Retained == "" || permitsLow(b.decision(), b.Retained))
	// Older kits could confirm a sample without measuring free memory.
	if ok && b.Confirmed.Available < 0 {
		b.Confirmed = sample{}
		b.Installed = b.Last.Available >= 0
	}
	return b, fields[1], fields[0], ok
}

func (b budget) choice() string {
	if b.Retained != "" {
		return b.Retained
	}
	return b.decision().pullName()
}

func small(id string) bool { e := Lookup(id); return e.Small != nil && *e.Small }
func permitsLow(d Decision, id string) bool {
	if !small(id) || d.State == "too small" || d.missing {
		return false
	}
	if d.State == "unread" {
		return d.Refusal(id, id) == ""
	}
	return d.Model == "" || Lookup(id).Class <= Lookup(d.Model).Class
}

func fitsTotal(id string, total int64) bool {
	e := Lookup(id)
	return e.ID != "" && (total == 0 || total >= e.Threshold)
}

func fitsAvailable(id string, available int64) bool {
	e := Lookup(id)
	return e.ID != "" && available >= e.Need
}

// A fresh numeric sample must support the installed class.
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
		// Without a free-memory reading, retain only the class verified by the installer.
		sameCard := ids == b.Cards || p.neverRead
		if d := b.decision(); sameCard && d.State == "unknown" && fitsTotal(modelFor(b.Total), p.ceiling) {
			// A running installation can retain its model across a failed reading.
			d.expected = modelFor(b.Total)
			return d
		}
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
		if Lookup(choice).Threshold == classes[len(classes)-1].mb {
			d.ceiling = classes[len(classes)-1].mb
		}
	}
	return d
}

// UpdateBudget reads a driver UUID, total MiB and available MiB per card. A question mark means unknown.
func UpdateBudget(dir string, r io.Reader, first bool, now time.Time, installedSmall string) (Decision, error) {
	return updateBudget(dir, r, first, now, installedSmall, nil)
}

func updateBudget(dir string, r io.Reader, first bool,
	now time.Time, installedSmall string, plan *Rollout) (Decision, error) {
	var zero Decision
	const limit = 16 << 10
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || len(raw) > limit {
		return zero, errors.New("card readings could not be read within their size limit")
	}
	b, previous, choice, ok := readBudget(dir)
	// A clock correction invalidates the sampling interval but preserves the verified class.
	if ok && b.Last.At > now.Unix() {
		b.Previous, b.Last = sample{}, sample{}
		if b.Confirmed.At > now.Unix() {
			b.Confirmed.At = 1
		}
	}
	cards, err := parseCardReadings(raw)
	if err != nil {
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
		// Only the freest card needs to host the model.
		if r.available < 0 {
			complete = false
		} else {
			available = max(available, r.available)
		}
	}
	// Cap free memory at the capacity of the smallest card.
	available = min(available, total)
	ids := cardSet(seen, "")
	if unreadTotal {
		if ok && (len(cards) == 0 || b.Cards == ids) && b.verified(choice, now) && fitsTotal(choice, total) {
			return Decision{State: "decided", Model: choice, Pressure: b.decision().Pressure}, nil
		}
		// A retained model does not grant permission to serve.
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
		return zero, fmt.Errorf("no supported card: %d MiB total, need at least %d MiB. "+
			"Check the selected cards with nvidia-smi -L and use a larger card", total, classes[len(classes)-1].mb)
	}
	if !ok || b.Cards != ids || b.Total != total {
		b = budget{Cards: ids, Total: total}
		_, err := os.Lstat(filepath.Join(dir, pullFile))
		if ok || os.IsNotExist(err) && len(readFile(dir, "work-memory-a.json")) == 0 &&
			len(readFile(dir, "work-memory-b.json")) == 0 {
			b.Installed = complete && !first
		} else {
			first = false
		}
	}
	// A fresh sample can recover a refusal and raise the class once more that day.
	decision := b.decision()
	unknown := decision.State == "unknown"
	retry := decision.State == "too small" || unknown && complete
	sameDay := b.Last.At/86400 == now.Unix()/86400
	raise := ok && sameDay && b.Raise && complete && classRank(fitted(total, available)) > classRank(decision.Model)
	if ok && sameDay && !retry && !raise && choice == decision.pullName() {
		return b.finish(dir, previous, plan, false)
	}
	if !sameDay || retry || raise {
		if !complete {
			available = -1
		}
		current := sample{Available: available, At: now.Unix()}
		if !sameDay {
			b.Raise = false
		}
		if complete && (raise || unknown) {
			b.Previous, b.Confirmed, b.Raise = sample{}, current, false
		} else if complete && retry && fitted(total, available) != "" {
			b.Previous, b.Confirmed = sample{}, current
			b.Raise = fitted(total, available) != modelFor(total)
		} else if complete && (first && b.Last.At == 0 || consecutive(b.Last, current) &&
			b.Last.Available >= 0 && fitted(total, b.Last.Available) == fitted(total, available)) {
			b.Previous, b.Confirmed = b.Last, current
		}
		b.Last = current
	}
	b.Retained = ""
	if !b.validSelection() {
		b.Selected = ""
	}
	return b.finish(dir, previous, plan, true)
}

type reading struct{ total, available int64 }

func parseCardReadings(raw []byte) (map[string]reading, error) {
	var err error
	cards := map[string]reading{}
	rows := bufio.NewScanner(bytes.NewReader(raw))
	for rows.Scan() {
		parts := strings.Fields(rows.Text())
		if len(parts) != 3 || !uuidPattern.MatchString(parts[0]) || len(cards) >= 64 {
			return nil, errors.New("invalid card reading")
		}
		fp := hw.Fingerprint(parts[0])
		if _, exists := cards[fp]; exists {
			return nil, errors.New("duplicate card reading")
		}
		r := reading{available: -1}
		if parts[1] != "?" {
			r.total, err = strconv.ParseInt(parts[1], 10, 64)
			if err != nil || !validMB(r.total) {
				return nil, errors.New("unread card total")
			}
		}
		if parts[2] != "?" {
			r.available, err = strconv.ParseInt(parts[2], 10, 64)
			if err != nil || r.total == 0 || r.available < 0 || r.available > r.total {
				return nil, errors.New("invalid available memory")
			}
		}
		cards[fp] = r
	}
	return cards, rows.Err()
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

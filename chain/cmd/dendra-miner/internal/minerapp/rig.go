//go:build linux

package minerapp

import (
	"context"
	"encoding/json"
	"math/big"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
)

type tile struct {
	Slot                                           int
	Name, ID, Model, State, Level, Presence, Judge string
	GPU                                            gpuReading
	Income                                         income
	Height, Stake, Required                        string
	Issue, Advisory, Next                          string
	Memory                                         string
}

type overview struct {
	Tiles                           []tile
	Working, Unread                 int
	Watts, Limit, Today, Total      string
	PowerRead, TodayRead, TotalRead int
	Shared                          shared
}

// A reader arriving during a pass waits for that result. Only the monitor
// uses this cache. Commands and stake controls always verify their own target.
type monitor struct {
	cpu        cpuReading
	hardware   sync.Mutex
	batch      *readings
	mu         sync.Mutex
	slots      [64]*sample
	workers    chan struct{}
	ttl        time.Duration
	generation uint64

	searching        sync.Mutex
	search           *searchPanel
	searchExpires    time.Time
	searchGeneration uint64
}
type sample struct {
	done       chan struct{}
	page       page
	expires    time.Time
	generation uint64
}

func (m *monitor) invalidate() {
	m.mu.Lock()
	m.generation++
	m.mu.Unlock()
}

func (i *installation) readSlot(ctx context.Context, slot int, rig bool) page {
	m := &i.monitor
	m.mu.Lock()
	if m.workers == nil {
		m.workers = make(chan struct{}, 4)
	}
	old := m.slots[slot]
	if old != nil && (old.expires.IsZero() || old.generation == m.generation && time.Now().Before(old.expires)) {
		m.mu.Unlock()
		select {
		case <-old.done:
			return old.page
		case <-ctx.Done():
			return unavailable(slot)
		}
	}
	x := &sample{done: make(chan struct{}), generation: m.generation}
	m.slots[slot] = x
	m.mu.Unlock()
	// The result serves every reader, so the one who asked first may hang up.
	lasting, stop := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer stop()
	ttl := m.ttl
	select {
	case m.workers <- struct{}{}:
		limited, cancel := context.WithTimeout(lasting, 4*time.Second)
		x.page = i.view(limited, slot, "status", "miner", "", "", i.machine(limited, rig))
		if limited.Err() != nil {
			ttl = min(ttl, time.Second)
		}
		cancel()
		<-m.workers
	case <-lasting.Done():
		x.page, ttl = unavailable(slot), min(ttl, time.Second)
	}
	m.mu.Lock()
	x.expires = time.Now().Add(ttl)
	close(x.done)
	m.mu.Unlock()
	return x.page
}

func unavailable(slot int) page {
	return page{View: "status", Slot: slot, Problem: "The reading timed out.", Tile: tile{Slot: slot, State: "Not read", Level: levelUnread, Issue: "The reading timed out."}}
}

func (i *installation) rigView(ctx context.Context) page {
	p := page{View: "rig"}
	slots, err := i.cards()
	if err != nil {
		p.Problem = sentence(err)
		return p
	}
	r := &overview{Tiles: make([]tile, len(slots))}
	p.Rig = r
	work := make(chan int, len(slots))
	for k := range slots {
		work <- k
	}
	close(work)
	var wg sync.WaitGroup
	wg.Go(func() { p.Search = i.webSearch(ctx) })
	for range min(4, len(slots)) {
		wg.Go(func() {
			for k := range work {
				row := i.readSlot(ctx, k, true)
				r.Tiles[k] = row.Tile
				if k == 0 {
					p.JudgeResult = row.JudgeResult
				}
			}
		})
	}
	wg.Wait()
	var watts, limit float64
	var total, today, apart, apartToday big.Int
	wallets := map[string]bool{}
	seen := map[string]bool{}
	for _, v := range r.Tiles {
		if v.State == "Working" {
			r.Working++
		} else if v.State == "Not read" {
			r.Unread++
		}
		w, we := strconv.ParseFloat(v.GPU.Watts, 64)
		ceiling, bad := strconv.ParseFloat(v.GPU.Limit, 64)
		if we == nil && bad == nil {
			watts += w
			limit += ceiling
			r.PowerRead++
		}
		if v.ID == "" || seen[v.ID] {
			continue
		}
		seen[v.ID] = true
		if w := v.Income.Shared; w.Total != "" && !wallets[w.Address] {
			wallets[w.Address] = true
			for sum, raw := range map[*big.Int]string{&apart: w.Total, &apartToday: w.Today} {
				if n, ok := new(big.Int).SetString(raw, 10); ok {
					sum.Add(sum, n)
				}
			}
		}
		if n, ok := new(big.Int).SetString(v.Income.Total, 10); ok {
			total.Add(&total, n)
			r.TotalRead++
		}
		if n, ok := new(big.Int).SetString(v.Income.Today, 10); ok {
			today.Add(&today, n)
			r.TodayRead++
		}
	}
	if r.PowerRead > 0 {
		r.Watts = strconv.FormatFloat(watts, 'f', 0, 64)
		r.Limit = strconv.FormatFloat(limit, 'f', 0, 64)
	}
	if len(wallets) > 0 {
		r.Shared = shared{Total: apart.String(), Today: apartToday.String()}
	}
	if r.TotalRead > 0 {
		r.Total = total.String()
	}
	if r.TodayRead > 0 {
		r.Today = today.String()
	}
	return p
}

func (p *page) describe(t target, b map[string]any, models []string, gpu gpuReading, earning group) {
	v := &p.Tile
	v.Slot, v.Name, v.GPU = t.Slot, t.Name, gpu

	v.Presence = proof(b)
	v.Judge = word(value(b, "judge", "role"))
	v.Model = strings.Join(models, ", ")
	if v.Model == "" && t.CID != "" {
		if name := configuredModels(t.Conf["models"]); name != "" {
			v.Model = name + " (configured)"
		}
	}
	for _, f := range earning.Fields {
		switch f.Label {
		case "Kit", "Peer port":
			v.Advisory = f.Value
		case "Reading":
			v.Issue = f.Value
		case "Next step":
			v.Next = f.Value
		}
	}
	v.Level, v.State = levelUnread, "Not read"
	switch {
	case p.Problem != "":
		v.Issue = p.Problem
	case t.Pause != "":
		v.Level, v.State = levelUnread, t.Pause
	case t.State != "running":
		v.Level, v.State = levelBad, "Stopped"
	case value(b, "registration", "state") == "deferred" || item(b, "registration", "owner_wait") == true:
		v.Level, v.State = levelWarn, "Warming"
	default:
		var updateNote string
		for _, c := range p.Cards {
			if c.Level == levelOK {
				continue
			}
			// A missing schedule says nothing about work the card is doing now.
			if c == updateCard("none") || c == updateCard("legacy") {
				updateNote = c.Text
				continue
			}
			if c.Level != levelUnread {
				v.Level, v.State = c.Level, "Check"
			}
			if v.Issue == "" {
				v.Issue = c.Text
			}
			return
		}
		if diskFailed(b) {
			v.State, v.Level, v.Issue = "Check", levelBad, "Free space is below the disk floor."
			return
		}
		if value(b, "models", "state") == "refused" {
			v.State, v.Level, v.Issue = "Check", levelBad, "Model declaration refused."
			return
		}
		if len(earning.Fields) > 1 && earning.Fields[1].Label == "Reading" {
			v.Level, v.State = levelBad, "Check"
			return
		}
		switch {
		case v.ID == "" || v.Stake == "" || v.Required == "":
			v.Issue = "A chain reading is missing."
		case len(models) == 0 || v.Model == "None" || value(b, "models", "state") == "unread":
			v.Issue = "The served models could not be confirmed."
		case gpu.incomplete() && cardRE.MatchString(t.Env["DENDRA_GPU_UUID"]):
			v.Issue = "A hardware reading is missing."
		}
		if v.Issue != "" {
			return
		}
		held, _ := strconv.ParseUint(v.Stake, 10, 64)
		needed, _ := strconv.ParseUint(v.Required, 10, 64)
		if held < needed {
			v.Level, v.State, v.Issue = levelBad, "Check", "Stake is below the requirement."
			return
		}
		v.Level, v.State = levelOK, "Working"
		if updateNote != "" {
			v.Level, v.Advisory = levelWarn, updateNote
		}
	}
}

func (i *installation) monitorDoc(ctx context.Context, t target) (map[string]any, string) {
	if t.State != "running" {
		return nil, ""
	}
	doc := i.doc(ctx, t.CID, minerBin, "app-monitor")
	if doc != nil {
		if value(doc, "schema") != "1" {
			return nil, ""
		}
		switch role := value(doc, "role"); role {
		case identity.RoleJudge, identity.RoleMiner, identity.RoleBoth:
			return doc, role
		}
		return doc, ""
	}
	// Older images lack app-monitor. Read only an explicit, valid role
	// from the verified mount. The CPU judge also needs container settings.
	path := filepath.Join(t.Dir, "dendra-miner.conf")
	raw, err := readSmall(path)
	s, parseErr := config.Parse(path, []byte(raw))
	if err != nil || parseErr != nil || s.Network != "mainnet" || t.Conf["judge"] != s.Judge || s.Engine == "http://ollama-cpu:11434" {
		return nil, ""
	}
	switch s.Judge {
	case "on":
		return nil, identity.RoleBoth
	case "off", "auto":
		return nil, identity.RoleMiner
	}
	return nil, ""
}

func (i *installation) readMoney(ctx context.Context, t target, b map[string]any, role string, monitor map[string]any, v *tile) {
	node := endpoint(value(b, "identity", "active_node"))
	if node == "" || v.ID == "" || t.State != "running" {
		return
	}
	read := func(args ...string) map[string]any {
		return i.doc(ctx, t.CID, append([]string{"dendrad"}, append(args, "--node", node)...)...)
	}
	tip, _ := monitor["tip"].(map[string]any)
	bundled := monitor["status"] != nil
	if !bundled {
		tip = read("status")
	}
	h, at := chainTip(tip)
	if h == "" {
		return
	}
	v.Height = h
	q := func(args ...string) map[string]any {
		return read(append(append([]string{"query", "jobs"}, args...), "--height", h, "--output", "json")...)
	}
	rec, _ := monitor["miner"].(map[string]any)
	if !bundled {
		rec, _ = q("get-miner", v.ID)["miner"].(map[string]any)
	}
	if value(rec, "miner_id") == v.ID && account(value(rec, "creator")) != "" && account(value(rec, "operator")) != "" {
		v.Stake = zeroCount(rec, "stake")
	}
	if role != "" {
		at := at.Unix()
		reqDoc := monitor["required"]
		if !bundled {
			reqDoc = q("required-stake", role, "--at-time", strconv.FormatInt(at, 10))
		}
		raw, err := json.Marshal(reqDoc)
		if req, ok := identity.ParseRoleStake(raw, at); err == nil && ok {
			v.Required = strconv.FormatUint(req.Required, 10)
		}
	}
}
func zeroCount(m map[string]any, k string) string {
	if _, ok := m[k]; !ok {
		return "0"
	}
	return count(value(m, k))
}
func shown(raw string) string {
	if raw == "" {
		return "Not read"
	}
	return raw
}
func unit(raw, suffix string) string {
	if raw == "" {
		return "Not read"
	}
	return raw + suffix
}

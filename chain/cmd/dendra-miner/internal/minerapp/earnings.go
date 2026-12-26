//go:build linux

package minerapp

import (
	"context"
	"math/big"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var addrRE = regexp.MustCompile(`^dendra1[02-9ac-hj-np-z]{38,58}$`)

func account(s string) string {
	if addrRE.MatchString(s) {
		return s
	}
	return ""
}

var digits = regexp.MustCompile(`^[0-9]{1,78}$`)

func amount(raw string) string {
	if !digits.MatchString(raw) {
		return ""
	}
	raw = strings.TrimLeft(raw, "0")
	if len(raw) < 7 {
		raw = strings.Repeat("0", 7-len(raw)) + raw
	}
	n := len(raw) - 6
	return strings.TrimRight(strings.TrimRight(raw[:n]+"."+raw[n:], "0"), ".") + " DNDR"
}

type chainRead func(...string) map[string]any

func (i *installation) earnings(ctx context.Context, t target, b map[string]any, role, requested, jobID string) ([]group, group) {
	g := group{Title: "On-chain account"}
	ledger := group{Title: "Payments and adjustments in this block"}
	node := endpoint(value(b, "identity", "active_node"))
	id := word(value(b, "identity", "id"))
	read := func(args ...string) map[string]any {
		if node == "" || id == "" || t.CID == "" {
			return nil
		}
		return i.doc(ctx, t.CID, append([]string{"dendrad"}, append(args, "--node", node)...)...)
	}
	h, stamp := chainTip(read("status"))
	latest, _ := strconv.ParseInt(h, 10, 64)
	if requested != "" && h != "" {
		n, e := strconv.ParseInt(requested, 10, 64)
		if e != nil || n < 1 || n > latest {
			h = ""
		} else {
			h = strconv.FormatInt(n, 10)
		}
	}
	q := func(args ...string) map[string]any {
		if h == "" {
			return nil
		}
		return read(append(append([]string{"query"}, args...), "--height", h, "--output", "json")...)
	}
	rec, _ := q("jobs", "get-miner", id)["miner"].(map[string]any)
	if value(rec, "miner_id") != id {
		rec = nil
	}
	owner, op := account(value(rec, "creator")), account(value(rec, "operator"))
	pay := account(value(rec, "payout_address"))
	if v, ok := rec["payout_address"]; !ok || v == "" {
		pay = op
	}
	g.add("Block height", h)
	g.add("Node tip time", dated(stamp, 2*time.Minute))
	g.add("Operator", op)
	g.add("Owner", owner)
	mode := ""
	if owner != "" && op != "" {
		mode = "Machine"
		if owner != op {
			mode = "Owner wallet"
		}
	}
	g.add("Registration mode", mode)
	if requested == "" {
		g.add("Payment destination", pay)
	} else {
		g.add("Payment destination at this block", pay)
	}
	if requested == "" && pay != "" && mode != "" {
		on, review := i.commands(t), "This prints the installer's plan and changes nothing. Add --yes to apply it to the rig's installed slots."
		kit := on.Kit
		if kit == "" {
			kit = "deploy/mainnet-miner"
			review = "Run it from the signed kit clone. " + review
		}
		if on.Distro != "" {
			review = "Open the Linux shell with wsl.exe -d " + on.Distro + " and run it there. " + review
		}
		command := `read -r -p 'New payout address: ' payout && [[ "$payout" == dendra1* ]] && bash ` + shellQuote(kit+"/install.sh") + ` --network mainnet --dir ` + shellQuote(filepath.Dir(i.root))
		if mode == "Owner wallet" {
			command += " --owner-signs --owner " + owner
		}
		g.add("Change payment destination", command+` --wallet "$payout"`)
		g.add("Review before applying", review)
		if mode == "Owner wallet" {
			g.add("Owner signature", "The owner must sign the change on chain.")
		}
	}
	label := func(s, a string) string {
		if a == "" {
			a = unknown
		}
		return s + " · " + a
	}
	stake := value(rec, "stake")
	if _, ok := rec["stake"]; !ok && owner != "" && op != "" {
		stake = "0"
	}
	g.add(label("Bonded stake", owner), amount(stake))
	var req map[string]any
	if role != "" {
		req = q("jobs", "required-stake", role)
	}
	required := value(req, "required_stake_udndr")
	if at, e := strconv.ParseInt(value(req, "at_time"), 10, 64); e != nil || at < 1 {
		required = ""
	} else if _, ok := req["required_stake_udndr"]; !ok {
		required = "0"
	}
	stakeAccount := owner
	if stakeAccount == "" {
		stakeAccount = account(t.Conf["owner"])
		if stakeAccount == "" {
			stakeAccount = account(value(b, "identity", "address"))
		}
	}
	g.add(label("Required stake", stakeAccount), amount(required))
	for _, a := range distinctAccounts(pay, op, owner, account(value(b, "identity", "address")), account(t.Conf["wallet"]), account(t.Conf["owner"])) {
		bal, _ := q("bank", "balance", a, "udndr")["balance"].(map[string]any)
		n := ""
		if value(bal, "denom") == "udndr" {
			n = amount(value(bal, "amount"))
		}
		g.add(label("Balance", a), n)
	}
	if pay == "" {
		g.add(label("Balance", ""), "")
	}
	var block map[string]any
	if h != "" {
		block = read("query", "block-results", h, "--output", "json")
	}
	ledger.add("Block height", h)
	if value(block, "height") != h || h == "" {
		block = nil
	}
	events, ok := paymentEvents(block)
	if ok && id != "" {
		for _, event := range events {
			if event.kind == "held_pay_paid" && event.a["miner_id"] == id && account(event.a["recipient"]) != "" {
				if n, err := strconv.ParseUint(event.a["amount_udndr"], 10, 64); err == nil && n > 0 {
					ledger.add("Earning status", "This block released held pay for this miner.")
					break
				}
			}
		}
	}
	summary := addPayments(&ledger, events, ok, id, owner, pay, q)
	summary.Title = "Block " + shown(h)
	hold := group{Title: "Job settlement"}
	hold.add("Job ID", word(jobID))
	held := ""
	if nameRE.MatchString(jobID) && h != "" && id != "" {
		record, _ := q("jobs", "get-job", jobID)["job"].(map[string]any)
		if value(record, "job_id") == jobID {
			if value(record, "miner_id") == id {
				hold.add("Job state", settlementState(value(record, "state")))
				held = heldAmount(i.doc(ctx, t.CID, minerBin, "app-held", node, h, jobID))
			}
			if records, ok := record["slash_records"].([]any); ok {
				for _, entry := range records {
					slash, _ := entry.(map[string]any)
					if value(slash, "miner_id") != id {
						continue
					}
					hold.add(label("Stake penalty recorded at settlement", owner), amount(value(slash, "amount")))
					hold.add(label("Held pay forfeited at settlement (miner owner)", owner), amount(value(slash, "held_pay_forfeited")))
				}
			}
		}
	}
	hold.add(label("Held at this block", pay), held)
	return []group{g, ledger, hold}, summary
}

var jobStateRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.+ -]{0,100}$`)

func settlementState(s string) string {
	if jobStateRE.MatchString(s) {
		return s
	}
	return ""
}
func distinctAccounts(as ...string) []string {
	var out []string
	seen := map[string]bool{}
	for _, a := range as {
		if a != "" && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}

type payEvent struct {
	kind string
	a    map[string]string
}

func paymentEvents(d map[string]any) ([]payEvent, bool) {
	if _, ok := d["finalize_block_events"]; !ok {
		return nil, false
	}
	if _, ok := d["txs_results"]; !ok {
		return nil, false
	}
	var out []payEvent
	add := func(raw any) bool {
		if raw == nil {
			return true
		}
		list, ok := raw.([]any)
		if !ok {
			return false
		}
		for _, x := range list {
			m, _ := x.(map[string]any)
			kind := value(m, "type")
			if kind == "" {
				return false
			}
			attrs, ok := m["attributes"].([]any)
			if !ok && m["attributes"] != nil {
				return false
			}
			a := map[string]string{}
			for _, kv := range attrs {
				p, _ := kv.(map[string]any)
				k := value(p, "key")
				v, ok := p["value"].(string)
				if !ok || k == "" {
					return false
				}
				if _, dup := a[k]; dup {
					if kind == "transfer" || strings.HasPrefix(kind, "held_pay_") || strings.HasPrefix(kind, "audit_") {
						return false
					}
					continue
				}
				a[k] = v
			}
			out = append(out, payEvent{kind, a})
		}
		return true
	}
	if txs, ok := d["txs_results"].([]any); ok {
		for _, tx := range txs {
			m, ok := tx.(map[string]any)
			if !ok {
				return nil, false
			}
			if c, exists := m["code"]; exists && value(m, "code") != "0" {
				if _, e := strconv.ParseUint(value(m, "code"), 10, 32); e != nil || c == nil {
					return nil, false
				}
				continue
			}
			if !add(m["events"]) {
				return nil, false
			}
		}
	} else if d["txs_results"] != nil {
		return nil, false
	}
	ok := add(d["finalize_block_events"])
	return out, ok
}
func addPayments(g *group, events []payEvent, ok bool, id, owner, pay string, q chainRead) group {
	var summary group
	var due []string
	// Each debit and credit keeps its own address. The payee can change between blocks.
	labels := []string{"All jobs transfers to this address", "Pay queued for this miner (payment address at block end)", "Returned to client", "Held pay forfeited (miner owner at block end)", "Stake slashed by audit", "Held pay paid to recipient", "Held pay credited to stake"}
	type line struct {
		kind int
		addr string
	}
	sums := map[line]*big.Int{}
	var order []line
	unknownKind := map[int]bool{}
	add := func(kind int, addr, n string) {
		if _, err := strconv.ParseUint(n, 10, 64); err != nil || addr == "" {
			unknownKind[kind] = true
			return
		}
		k := line{kind, addr}
		if sums[k] == nil {
			sums[k] = new(big.Int)
			order = append(order, k)
		}
		v, _ := new(big.Int).SetString(n, 10)
		sums[k].Add(sums[k], v)
	}
	jobsRead := map[string]map[string]any{}
	job := func(key string) map[string]any {
		if r, has := jobsRead[key]; has {
			return r
		}
		if !nameRE.MatchString(key) || len(jobsRead) >= 12 {
			return nil
		}
		r, _ := q("jobs", "get-job", key)["job"].(map[string]any)
		if value(r, "job_id") != key {
			r = nil
		}
		jobsRead[key] = r
		return r
	}
	for _, e := range events {
		a := e.a
		if e.kind == "transfer" && a["sender"] == jobsModule && a["recipient"] == pay && strings.HasSuffix(a["amount"], "udndr") {
			add(0, pay, strings.TrimSuffix(a["amount"], "udndr"))
			continue
		}
		if e.kind == "audit_retention_unwound" {
			j := job(a["job_id"])
			if j == nil {
				unknownKind[2] = true
			} else if value(j, "miner_id") == id {
				add(2, account(value(j, "client")), a["refunded"])
			}
			continue
		}
		switch e.kind {
		case "held_pay_paid", "held_pay_queued", "held_pay_forfeited", "held_pay_staked", "audit_clawback":
			if word(a["miner_id"]) == "" {
				ok = false
			}
		}
		if a["miner_id"] != id {
			continue
		}
		switch e.kind {
		case "held_pay_paid":
			add(5, account(a["recipient"]), a["amount_udndr"])
		case "held_pay_staked":
			add(6, owner, a["amount_udndr"])
		case "held_pay_queued":
			add(1, pay, a["amount_udndr"])
			at, err := strconv.ParseInt(a["completion_time"], 10, 64)
			when := "Not read"
			if err == nil && at > 0 && at <= 253402300799 {
				when = time.Unix(at, 0).UTC().Format("2006-01-02 15:04:05 UTC")
			}
			due = append(due, when)
		case "held_pay_forfeited":
			add(3, owner, a["amount_udndr"])
		case "audit_clawback":
			add(4, owner, a["slashed"])
			add(2, account(value(job(a["job_id"]), "client")), a["refunded"])
		}
	}
	for n, l := range labels {
		seen := false
		for _, k := range order {
			if k.kind == n {
				val := ""
				if ok && !unknownKind[n] {
					val = amount(sums[k].String())
				}
				g.add(l+" · "+k.addr, val)
				seen = true
			}
		}
		if !seen {
			a := pay
			if n == 2 {
				a = "clients of " + id
			} else if n == 3 || n == 4 || n == 6 {
				a = owner
			}
			if a == "" {
				a = unknown
			}
			v := ""
			if ok && id != "" && owner != "" && pay != "" && !unknownKind[n] {
				if n == 2 {
					v = "No refund recorded"
				} else {
					v = amount("0")
				}
			}
			g.add(l+" · "+a, v)
		}
	}
	for _, k := range []int{5, 1, 6, 2, 3, 4} {
		var total big.Int
		for key, n := range sums {
			if key.kind == k {
				total.Add(&total, n)
			}
		}
		display := ""
		if ok && id != "" && owner != "" && pay != "" && !unknownKind[k] {
			display = amount(total.String())
		}
		summary.add([]string{"", "Queued", "Returned to clients", "Pay forfeited", "Stake slashed", "Received", "Credited to stake"}[k], display)
		if k == 1 && display != "" && len(due) > 0 {
			summary.add("Due when queued", strings.Join(due, ", "))
		}
	}
	return summary
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func chainTip(d map[string]any) (string, time.Time) {
	ni, _ := d["node_info"].(map[string]any)
	if ni == nil {
		ni, _ = d["NodeInfo"].(map[string]any)
	}
	sync, _ := d["sync_info"].(map[string]any)
	if sync == nil {
		sync, _ = d["SyncInfo"].(map[string]any)
	}
	h := value(sync, "latest_block_height")
	stamp, _ := time.Parse(time.RFC3339Nano, value(sync, "latest_block_time"))
	lag := time.Since(stamp)
	latest, err := strconv.ParseInt(h, 10, 64)
	if value(ni, "network") != "dendra" || sync["catching_up"] != false || err != nil || latest < 1 || lag > 2*time.Minute || lag < -2*time.Minute {
		h = ""
	}
	return h, stamp
}

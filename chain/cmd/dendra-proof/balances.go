package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	supplyPath  = "/cosmos/bank/v1beta1/supply/by_denom?denom=udndr"
	vestingType = "/cosmos.vesting.v1beta1.PeriodicVestingAccount"
	unread      = "?"
)

var (
	errFuture     = errors.New("cannot query with height in the future")
	address       = regexp.MustCompile("^dendra1[0-9a-z]{38,58}$")
	decimalAmount = regexp.MustCompile("^[0-9]{1,31}([.][0-9]{1,18})?$")
	capAmount     = new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)
)

func blockHeader(header object) (int64, string, time.Time, string, error) {
	height, ok := number(str(header["height"]))
	if !ok || height < 1 {
		return 0, "", time.Time{}, "", fmt.Errorf("the latest block has no positive height: '%s'", str(header["height"]))
	}
	raw := str(header["time"])
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || !strings.HasSuffix(raw, "Z") {
		return 0, "", time.Time{}, "", fmt.Errorf("the latest block has no UTC time: '%s'", raw)
	}
	network := str(header["chain_id"])
	if network == "" {
		return 0, "", time.Time{}, "", errors.New("the latest block has no chain_id: ''")
	}
	return height, raw, t, network, nil
}

type balanceCache struct {
	sync.Mutex
	answers map[string]balanceReply
}
type balanceReply struct {
	doc    object
	status int
	until  time.Time
}
type balanceRead struct {
	ctx        context.Context
	s          *service
	height     int64
	now        time.Time
	chain      string
	genesis    object
	genesisErr error
	reads      map[string]reply
}
type reply struct {
	doc object
	err error
}

// Cache failures too. A burst of readers must not restart a failed walk.
func (s *service) balanceAnswer(ctx context.Context, path string) (object, int) {
	cache := &s.balances
	cache.Lock()
	defer cache.Unlock()
	start := s.now()
	if a, ok := cache.answers[path]; ok && start.Before(a.until) {
		return a.doc, a.status
	}
	if cache.answers == nil {
		cache.answers = map[string]balanceReply{}
	}
	if s.mainnet {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
	}
	b := balanceRead{ctx: ctx, s: s, reads: map[string]reply{}}
	routes := []string{path}
	if s.mainnet {
		routes = []string{"/supply", "/pockets"}
	}
	for _, route := range routes {
		doc, key := b.read(route)
		status := 200
		if doc[key] == unread || s.mainnet && doc["unread"] != nil {
			status = 503
		}
		cache.answers[route] = balanceReply{doc: doc, status: status}
	}
	if s.mainnet {
		start = s.now()
	}
	for _, route := range routes {
		a := cache.answers[route]
		a.until = start.Add(time.Duration(s.ttl * float64(time.Second)))
		cache.answers[route] = a
	}
	a := cache.answers[path]
	return a.doc, a.status
}

func (b *balanceRead) get(path string) (object, error) {
	if cached, ok := b.reads[path]; ok {
		return cached.doc, cached.err
	}
	timeout := int64(10)
	if b.s.mainnet {
		timeout = 2
	}
	h := b.height
	if path == blocks+"latest" {
		h = 0
	}
	until := time.Now().Add(2 * time.Second)
	var doc object
	var err error
	for {
		doc, err = fetch(b.ctx, b.s.reader.client, b.s.rest+path, h, timeout, 4<<20)
		if err != errFuture || time.Now().After(until) || !pause(b.ctx, 100*time.Millisecond) {
			break
		}
	}
	if err != nil {
		if errors.Is(b.ctx.Err(), context.DeadlineExceeded) {
			err = errors.New("the balance read ran out of time")
		} else {
			err = fmt.Errorf("%s: %w", strings.Split(path, "?")[0], err)
		}
	}
	b.reads[path] = reply{doc, err}
	return doc, err
}

func (b *balanceRead) loadGenesis() {
	if b.genesis != nil || b.genesisErr != nil {
		return
	}
	f, err := os.Open(b.s.genesis)
	if err == nil {
		defer f.Close()
		data, e := io.ReadAll(io.LimitReader(f, (16<<20)+1))
		if e == nil && len(data) <= 16<<20 {
			b.genesis = decode(data)
		}
	}
	if b.genesis == nil {
		b.genesisErr = errors.New("the published genesis cannot be read")
	}
}

func (b *balanceRead) locked() ([]string, error) {
	b.loadGenesis()
	if b.genesisErr != nil {
		return nil, b.genesisErr
	}
	if gid := str(b.genesis["chain_id"]); gid != b.chain {
		return nil, fmt.Errorf("the published genesis is the chain '%s', the node serves '%s'", gid, b.chain)
	}
	list, ok := obj(obj(b.genesis["app_state"])["auth"])["accounts"].([]any)
	if !ok {
		return nil, errors.New("the published genesis: auth.accounts is not a list")
	}
	var locked []string
	distinct := set{}
	for _, x := range list {
		a := obj(x)
		if a["@type"] == vestingType {
			addr := str(obj(obj(a["base_vesting_account"])["base_account"])["address"])
			if !address.MatchString(addr) {
				return nil, fmt.Errorf("a vesting account of the genesis has no valid address: '%s'", addr)
			}
			locked = append(locked, addr)
			distinct[addr] = true
		}
	}
	if len(locked) != 3 || len(distinct) != 3 {
		return nil, fmt.Errorf("the published genesis lists %d locked account(s), the code writes exactly 3 distinct (genesis_mainnet.go::vestingPockets)", len(locked))
	}
	return locked, nil
}

func (b *balanceRead) validator(locked []string) (string, error) {
	projects, ok := obj(obj(obj(b.genesis["app_state"])["emission"])["params"])["project_addresses"].([]any)
	seen := set{}
	var other []string
	for _, x := range projects {
		a := str(x)
		if !address.MatchString(a) {
			ok = false
		}
		seen[a] = true
		if !slices.Contains(locked, a) {
			other = append(other, a)
		}
	}
	if !ok {
		return "", errors.New("the published genesis: emission.params.project_addresses is not a list of addresses")
	}
	if len(projects) != 4 || len(seen) != 4 || len(other) != 1 {
		return "", fmt.Errorf("the published genesis lists %d project address(es), %d of them not locked; the code writes 4 distinct, one of them the validator pocket (genesis_mainnet.go::projectPocketRoles)", len(projects), len(other))
	}
	return other[0], nil
}

func (b *balanceRead) roles() (map[string]string, error) {
	if b.s.genesis == "" {
		return nil, errors.New("no published genesis is configured (the addresses of the pockets come from it)")
	}
	locked, err := b.locked()
	if err != nil {
		return nil, err
	}
	validator, err := b.validator(locked)
	if err != nil {
		return nil, err
	}
	app := obj(b.genesis["app_state"])
	team := str(obj(obj(app["jobs"])["params"])["team_address"])
	if !slices.Contains(locked, team) {
		return nil, errors.New("the published genesis: jobs.params.team_address is not one of the locked accounts")
	}
	txs, ok := obj(app["genutil"])["gen_txs"].([]any)
	if !ok {
		return nil, errors.New("the published genesis: genutil.gen_txs is not a list")
	}
	signers := set{}
	for _, tx := range txs {
		msgs, ok := obj(obj(tx)["body"])["messages"].([]any)
		if !ok {
			return nil, errors.New("a genesis transaction: its messages are not a list")
		}
		for _, msg := range msgs {
			a := str(obj(msg)["delegator_address"])
			if obj(msg)["@type"] == "/cosmos.staking.v1beta1.MsgDelegate" && slices.Contains(locked, a) {
				signers[a] = true
			}
		}
	}
	if len(signers) != 1 {
		return nil, fmt.Errorf("%d locked accounts delegate at genesis; the treasury is told by being the only one", len(signers))
	}
	if signers[team] {
		return nil, errors.New("the only locked account that delegates at genesis is the team: the treasury cannot be told")
	}
	roles := map[string]string{"team": team, "validator": validator}
	for _, a := range locked {
		if signers[a] {
			roles["treasury"] = a
		} else if a != team {
			roles["startup"] = a
		}
	}
	return roles, nil
}

// A zero balance is a measured absence of coins. Missing fields are unread.
func amount(v any, what string) (*big.Int, error) {
	raw, ok := v.(string)
	if ok && len(raw) <= 31 && digits(raw) != "" {
		n, valid := new(big.Int).SetString(raw, 10)
		if valid && n.Cmp(capAmount) <= 0 {
			return n, nil
		}
	}
	value := fmt.Sprint(v)
	if ok {
		value = "'" + raw + "'"
	} else if v == nil {
		value = "None"
	}
	return nil, fmt.Errorf("%s is not an amount: %s", what, value)
}

func coin(d object, field, what string) (*big.Int, error) {
	c := obj(d[field])
	if _, ok := c["denom"]; !ok {
		return nil, fmt.Errorf("%s: the answer has no %s.denom", what, field)
	}
	if c["denom"] != "udndr" {
		return nil, fmt.Errorf("%s is not in udndr", what)
	}
	if _, ok := c["amount"]; !ok {
		return nil, fmt.Errorf("%s: the answer has no %s.amount", what, field)
	}
	return amount(c["amount"], what)
}

func (b *balanceRead) reserve() (string, error) {
	d, err := b.get("/cosmos/auth/v1beta1/module_accounts/emission")
	if err != nil {
		return "", err
	}
	a := obj(d["account"])
	if a["name"] != "emission" {
		return "", errors.New("the reserve account is not the emission module account")
	}
	id := str(obj(a["base_account"])["address"])
	if !address.MatchString(id) {
		return "", fmt.Errorf("the reserve account has no valid address: '%s'", id)
	}
	return id, nil
}

func (b *balanceRead) community() (string, error) {
	d, err := b.get("/cosmos/distribution/v1beta1/community_pool")
	if err != nil {
		return "", err
	}
	list, ok := d["pool"].([]any)
	if !ok {
		return "", errors.New("the community pool: not a list")
	}
	for _, x := range list {
		v := obj(x)
		if _, ok := v["denom"]; !ok {
			return "", errors.New("the community pool: the answer has no denom")
		}
		if v["denom"] == "udndr" {
			raw := str(v["amount"])
			if !decimalAmount.MatchString(raw) {
				return "", fmt.Errorf("the community pool amount is not a decimal: '%s'", raw)
			}
			n, _ := new(big.Rat).SetString(raw)
			if n.Cmp(new(big.Rat).SetInt(capAmount)) > 0 {
				return "", errors.New("the community pool exceeds the amount limit")
			}
			return raw, nil
		}
	}
	return "0", nil
}

func (b *balanceRead) part(addr, key string) (*big.Int, error) {
	if key == "balance_udndr" || key == "spendable_udndr" {
		label, prefix := "balance of "+addr, "balances"
		if key == "spendable_udndr" {
			label = "the spendable balance of " + addr
			prefix = "spendable_balances"
		}
		d, err := b.get("/cosmos/bank/v1beta1/" + prefix + "/" + addr + "/by_denom?denom=udndr")
		if err != nil {
			return nil, err
		}
		return coin(d, "balance", label)
	}
	path, label, field := "delegations/"+addr, "delegations of "+addr, "delegation_responses"
	if key == "unbonding_udndr" {
		path, label, field = "delegators/"+addr+"/unbonding_delegations", "unbonding of "+addr, "unbonding_responses"
	}
	d, err := b.get("/cosmos/staking/v1beta1/" + path + "?pagination.limit=1000")
	if err != nil {
		return nil, err
	}
	pg := obj(d["pagination"])
	if _, ok := d["pagination"]; !ok {
		return nil, fmt.Errorf("%s: the answer has no pagination", label)
	}
	if pg == nil || pg["next_key"] != nil && pg["next_key"] != "" || pg["nextKey"] != nil && pg["nextKey"] != "" {
		return nil, fmt.Errorf("%s do not fit one page: the sum would be partial", label)
	}
	list, ok := d[field].([]any)
	if !ok {
		return nil, fmt.Errorf("%s: not a list", label)
	}
	total := new(big.Int)
	for _, x := range list {
		owner, kind := obj(x), "unbonding"
		if key == "delegated_udndr" {
			owner, kind = obj(owner["delegation"]), "delegation"
		}
		if owner["delegator_address"] != addr {
			return nil, fmt.Errorf("%s does not belong to %s", kind, addr)
		}
		if key == "delegated_udndr" {
			n, err := coin(obj(x), "balance", "a delegation of "+addr)
			if err != nil {
				return nil, err
			}
			total.Add(total, n)
		} else {
			entries, ok := obj(x)["entries"].([]any)
			if !ok {
				return nil, fmt.Errorf("an unbonding of %s: entries is not a list", addr)
			}
			for _, e := range entries {
				n, err := amount(obj(e)["balance"], "an unbonding entry of "+addr)
				if err != nil {
					return nil, err
				}
				total.Add(total, n)
			}
		}
	}
	return total, nil
}

var parts = []string{"balance_udndr", "delegated_udndr", "unbonding_udndr"}

func (b *balanceRead) account(a string, reserve bool) (object, *big.Int, error) {
	row := object{"address": a}
	total := new(big.Int)
	for i, k := range parts {
		n := new(big.Int)
		if !reserve || i == 0 {
			var err error
			n, err = b.part(a, k)
			if err != nil {
				return nil, nil, err
			}
		}
		row[k] = n.String()
		total.Add(total, n)
	}
	row["total_udndr"] = total.String()
	return row, total, nil
}

func note(doc object, key, label string, err error) {
	messages, _ := doc[key].([]string)
	if label != "" {
		label += ": "
	}
	doc[key] = append(messages, label+err.Error())
}

func (b *balanceRead) read(route string) (object, string) {
	doc := object{"denom": "udndr", "chain_id": unread, "height": unread, "block_time": unread, "total_supply_udndr": unread}
	key := "circulating_udndr"
	if route == "/supply" {
		maps.Copy(doc, object{"excluded": []object{}, "excluded_total_udndr": unread, "community_pool_udndr": unread, "validator_pocket": unread, "method": supplyMethod})
	} else {
		key = "outside_pockets_udndr"
		maps.Copy(doc, object{"pockets": blankPockets(), "pockets_total_udndr": unread, "jobs_common_fund_udndr": unread, "method": pocketMethod})
	}
	doc[key] = unread
	block, err := b.get(blocks + "latest")
	var ts string
	if err == nil {
		b.height, ts, b.now, b.chain, err = blockHeader(obj(obj(block["block"])["header"]))
	}
	if err == nil && !b.s.acceptsChain(b.chain) {
		err = errors.New("the latest block is from a different chain")
	}
	if err != nil {
		note(doc, "unread", "height", err)
		return doc, key
	}
	doc["height"] = b.height
	doc["block_time"] = ts
	doc["chain_id"] = b.chain
	d, err := b.get(supplyPath)
	var total *big.Int
	if err == nil {
		total, err = coin(d, "amount", "total supply")
	}
	if err != nil {
		note(doc, "unread", "total supply", err)
	} else if total.Sign() == 0 {
		label := ""
		if route == "/pockets" {
			label = "total supply"
		}
		note(doc, "unread", label, errors.New("total supply: it is zero, which no chain of this network holds"))
		total = nil
	} else {
		doc["total_supply_udndr"] = total.String()
	}
	if route == "/supply" {
		b.supply(doc, total)
	} else {
		b.pockets(doc, total)
	}
	return doc, key
}

func (b *balanceRead) supply(doc object, total *big.Int) {
	if pool, err := b.community(); err != nil {
		note(doc, "notes", "community pool", err)
	} else {
		doc["community_pool_udndr"] = pool
	}
	reserve, err := b.reserve()
	if err != nil {
		note(doc, "unread", "emission account", err)
	}
	locked, err := b.locked()
	if err != nil {
		note(doc, "unread", "project pockets", err)
	}
	excluded := new(big.Int)
	rows := []object{}
	for i, a := range append([]string{reserve}, locked...) {
		if a == "" {
			continue
		}
		kind := "project_pocket"
		if i == 0 {
			kind = "emission_account"
		}
		row, n, err := b.account(a, i == 0)
		if err != nil {
			note(doc, "unread", kind+" "+a, err)
			continue
		}
		row["kind"] = kind
		rows = append(rows, row)
		excluded.Add(excluded, n)
	}
	doc["excluded"] = rows
	if locked == nil {
		note(doc, "notes", "validator pocket", errors.New("the project pockets are unread, so the validator pocket cannot be told from them"))
	} else if a, err := b.validator(locked); err != nil {
		note(doc, "notes", "validator pocket", err)
	} else if row, _, err := b.account(a, false); err != nil {
		note(doc, "notes", "validator pocket", err)
	} else {
		doc["validator_pocket"] = row
	}
	if len(rows) == 4 {
		doc["excluded_total_udndr"] = excluded.String()
		if total != nil {
			if excluded.Cmp(total) > 0 {
				note(doc, "unread", "", fmt.Errorf("the excluded accounts hold %s, more than the total supply %s: the terms disagree", excluded, total))
			} else {
				doc["circulating_udndr"] = new(big.Int).Sub(total, excluded).String()
			}
		}
	}
}

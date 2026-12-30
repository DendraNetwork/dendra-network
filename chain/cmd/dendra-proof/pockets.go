package main

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
)

var splitKeys = []string{"reserve", "work_pool", "avail_pool"}

func blankPockets() []object {
	rows := []object{}
	for _, name := range []string{"reserve", "community", "treasury", "startup", "validator", "team"} {
		row := object{"pocket": name, "total_udndr": unread}
		if name == "community" {
			row["held_by"] = "the community pool of x/distribution"
			row["community_pool_udndr"] = unread
		} else {
			row["address"] = unread
			row["balance_udndr"] = unread
			if name == "reserve" {
				row["held_by"] = "the emission module account"
				row["emission_account"] = object{"reserve_udndr": unread, "work_pool_udndr": unread, "avail_pool_udndr": unread, "judge_fees_and_unswept_udndr": unread}
			} else {
				row["delegated_udndr"] = unread
				row["unbonding_udndr"] = unread
				if name == "validator" {
					row["held_by"] = "an account"
				} else {
					row["held_by"] = "a periodic vesting account"
					row["vesting"] = unread
				}
			}
		}
		rows = append(rows, row)
	}
	return rows
}

func coins(x any, label string) (*big.Int, error) {
	values, ok := x.([]any)
	if !ok || len(values) > 1 {
		return nil, fmt.Errorf("%s is not a list of at most one coin", label)
	}
	if len(values) == 0 {
		return new(big.Int), nil
	}
	if obj(values[0])["denom"] != "udndr" {
		return nil, fmt.Errorf("%s is not in udndr", label)
	}
	return amount(obj(values[0])["amount"], label)
}

func (b *balanceRead) vesting(addr string) (object, error) {
	d, err := b.get("/cosmos/auth/v1beta1/accounts/" + addr)
	if err != nil {
		return nil, err
	}
	a := obj(d["account"])
	base := obj(a["base_vesting_account"])
	what := "the vesting account " + addr
	if a["@type"] != vestingType {
		return nil, fmt.Errorf("%s is not a periodic vesting account on chain", what)
	}
	if obj(base["base_account"])["address"] != addr {
		return nil, fmt.Errorf("%s: the answer is about another address", what)
	}
	original, err := coins(base["original_vesting"], what+", original vesting")
	if err != nil {
		return nil, err
	}
	delegated, err := coins(base["delegated_vesting"], what+", delegated vesting")
	if err != nil {
		return nil, err
	}
	start, err := amount(a["start_time"], what+", start time")
	if err != nil {
		return nil, err
	}
	end, err := amount(base["end_time"], what+", end time")
	if err != nil {
		return nil, err
	}
	periods, ok := a["vesting_periods"].([]any)
	if !ok || len(periods) == 0 {
		return nil, fmt.Errorf("%s has no list of periods", what)
	}
	clock := new(big.Int).Set(start)
	total, unlocked := new(big.Int), new(big.Int)
	var next *big.Int
	value := "0"
	for _, p := range periods {
		length, err := amount(obj(p)["length"], what+", a period length")
		if err != nil {
			return nil, err
		}
		if length.Sign() == 0 {
			return nil, fmt.Errorf("%s: a period has no length", what)
		}
		n, err := coins(obj(p)["amount"], what+", a period amount")
		if err != nil {
			return nil, err
		}
		clock.Add(clock, length)
		total.Add(total, n)
		if clock.Cmp(big.NewInt(b.now.Unix())) <= 0 {
			unlocked.Add(unlocked, n)
		} else if next == nil {
			next = new(big.Int).Set(clock)
			value = n.String()
		}
	}
	if total.Cmp(original) != 0 {
		return nil, fmt.Errorf("%s: its periods hold %s, its original vesting is %s", what, total, original)
	}
	if clock.Cmp(end) != 0 {
		return nil, fmt.Errorf("%s: its periods end at %s, the account says %s", what, clock, end)
	}
	if delegated.Cmp(original) > 0 {
		return nil, fmt.Errorf("%s: more delegated vesting than was ever vesting", what)
	}
	return object{"original_udndr": original.String(), "unlocked_udndr": unlocked.String(), "locked_udndr": new(big.Int).Sub(original, unlocked).String(),
		"delegated_vesting_udndr": delegated.String(), "start_unix": start, "end_unix": end, "periods": len(periods), "next_unlock_unix": next, "next_unlock_udndr": value, "spendable_udndr": unread}, nil
}

func (b *balanceRead) emission(split object, balance *big.Int) error {
	d, err := b.get("/dendra/emission/v1/pools")
	if err != nil {
		return err
	}
	held := new(big.Int)
	values := object{}
	for _, k := range splitKeys {
		if _, ok := d[k]; !ok {
			return fmt.Errorf("the emission counters: the answer has no %s", k)
		}
		n, err := amount(d[k], "the emission counter "+k)
		if err != nil {
			return err
		}
		values[k+"_udndr"] = n.String()
		held.Add(held, n)
	}
	for k, v := range values {
		split[k] = v
	}
	if balance != nil {
		if held.Cmp(balance) > 0 {
			return fmt.Errorf("they hold %s, more than the %s of the module account", held, balance)
		}
		split["judge_fees_and_unswept_udndr"] = new(big.Int).Sub(balance, held).String()
	}
	return nil
}

func (b *balanceRead) pockets(doc object, total *big.Int) {
	rows := doc["pockets"].([]object)
	held := new(big.Int)
	var balance *big.Int
	reserve, err := b.reserve()
	if err == nil {
		rows[0]["address"] = reserve
		balance, err = b.part(reserve, "balance_udndr")
	}
	if err != nil {
		note(doc, "unread", "reserve", err)
	} else {
		rows[0]["balance_udndr"] = balance.String()
		rows[0]["total_udndr"] = balance.String()
		held.Add(held, balance)
	}
	if err := b.emission(obj(rows[0]["emission_account"]), balance); err != nil {
		note(doc, "unread", "emission counters", err)
	}
	pool, err := b.community()
	if err != nil {
		note(doc, "unread", "community", err)
	} else {
		whole, _ := new(big.Int).SetString(strings.Split(pool, ".")[0], 10)
		rows[1]["community_pool_udndr"] = pool
		rows[1]["total_udndr"] = whole.String()
		held.Add(held, whole)
	}
	roles, err := b.roles()
	if err != nil {
		note(doc, "unread", "addresses of the pockets", err)
	} else {
		for _, row := range rows[2:] {
			name := str(row["pocket"])
			a := roles[name]
			row["address"] = a
			n := new(big.Int)
			complete := true
			for _, k := range parts {
				value, err := b.part(a, k)
				if err != nil {
					note(doc, "unread", name, err)
					complete = false
					continue
				}
				row[k] = value.String()
				n.Add(n, value)
			}
			if complete {
				held.Add(held, n)
				row["total_udndr"] = n.String()
			}
			if name == "validator" {
				continue
			}
			schedule, err := b.vesting(a)
			if err != nil {
				note(doc, "unread", name, err)
				continue
			}
			row["vesting"] = schedule
			spend, err := b.part(a, "spendable_udndr")
			if err != nil {
				note(doc, "unread", name, err)
				continue
			}
			if value, ok := new(big.Int).SetString(str(row["balance_udndr"]), 10); ok && spend.Cmp(value) > 0 {
				note(doc, "unread", name, fmt.Errorf("it may spend %s, more than its balance %s", spend, value))
			} else {
				schedule["spendable_udndr"] = spend.String()
			}
		}
	}
	d, err := b.get(jobsPath + "pools")
	if err == nil {
		v, ok := obj(d["pools"])["treasury"]
		if !ok {
			err = errors.New("the common fund: the answer has no pools.treasury")
		} else {
			var n *big.Int
			n, err = amount(v, "the common fund")
			if err == nil {
				doc["jobs_common_fund_udndr"] = n.String()
			}
		}
	}
	if err != nil {
		note(doc, "notes", "common fund", err)
	}
	if doc["unread"] == nil {
		if held.Cmp(total) > 0 {
			note(doc, "unread", "", fmt.Errorf("the pockets hold %s, more than the total supply %s: the terms disagree", held, total))
		} else {
			doc["pockets_total_udndr"] = held.String()
			doc["outside_pockets_udndr"] = new(big.Int).Sub(total, held).String()
		}
	}
}

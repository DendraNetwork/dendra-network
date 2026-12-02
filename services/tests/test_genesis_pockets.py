"""Bench of the reader of the genesis pockets (G137): the six pockets of the published genesis, the split of the emission
account and the sum against the total supply, every term read at a single height and returned with the answer, `?` for
any term that cannot be read.

What it holds, with the shipped functions and a fabricated chain (nothing of a real node is asked here; the same reader
runs against a disposable chain in dendra/onchain-staging/dendra_supply_disposable_test.sh):
  * the six pockets in order, each told from the published genesis (the team by jobs.params.team_address, the validator
    by emission.params.project_addresses, the treasury by the delegation it signed for genesis, the startup as the
    locked account that is left), and a genesis that does not tell them apart is `?`;
  * the sum: the pockets and what is outside them add up to the total supply, computed only when every term was read;
  * the rule of the zero: for every term, a read that fails, an answer without the field, a malformed amount, another
    denom makes the sum `?` and the answer 503, never a partial number and never a zero in place of the unread term;
  * the vesting of a locked pocket at the block time the answer gives: before the start, at a period boundary, in the
    middle, after the end, the remainder in the last period; an account that is not the periodic vesting account the
    genesis writes, or whose periods do not add up, is `?`;
  * the emission account: the reserve counter, the two released pools and what is left; counters above the balance are
    `?`;
  * the common fund of x/jobs is reported beside the sum: unread, it is a note, never a `?` of the sum;
  * the service reads once per window, and the route `GET /pockets` of the proof service serves the answer with its
    status, `/supply` unchanged.
"""
import calendar
import importlib
import json
import os
import sys
import threading
import time
from http.server import ThreadingHTTPServer
from urllib.error import HTTPError
from urllib.request import urlopen

import pytest

MODEA_DIR = os.environ.get("DENDRA_MODEA_DIR") or os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if not os.path.isfile(os.path.join(MODEA_DIR, "genesis_pockets.py")):
    raise FileNotFoundError(f"{MODEA_DIR}: genesis_pockets.py is not there, so this bench has no subject")
sys.path.insert(0, MODEA_DIR)
cs = importlib.import_module("circulating_supply")
gp = importlib.import_module("genesis_pockets")

A = {n: "dendra1" + n * 38 for n in "qpzrvm"}            # valid-shaped addresses
RESERVE, TREASURY, STARTUP, TEAM, VALIDATOR, OTHER = A["q"], A["p"], A["z"], A["r"], A["v"], A["m"]
LOCKED = [STARTUP, TEAM, TREASURY]                        # not in the order of the pockets: the roles are read, not guessed
PROJECT = [VALIDATOR, TREASURY, STARTUP, TEAM]            # genesis_mainnet.go::projectPocketRoles
TOTAL = 10_000_000_000_000
HEIGHT = 4242
CHAIN_ID = "dendra-1"
DAY = 86400
PERIOD = 2_592_000


def unix(text):
    return calendar.timegm(time.strptime(text, "%Y-%m-%dT%H:%M:%SZ"))


START = unix("2026-12-01T12:00:00Z")
# locked at genesis, periods: the table of the mainnet genesis (supply.pockets and supply.vesting)
VESTING = {TREASURY: (1_600_000_000_000, 24), STARTUP: (800_000_000_000, 24), TEAM: (400_000_000_000, 12)}


def periods_of(locked, n):
    each = locked // n
    return [(PERIOD, each)] * (n - 1) + [(PERIOD, locked - each * (n - 1))]


def coin(v, denom="udndr"):
    return [{"denom": denom, "amount": str(v)}]


def vesting_stub(addr):
    return {"@type": cs.VESTING_TYPE, "base_vesting_account": {"base_account": {"address": addr}}}


def delegate_tx(delegator, kind="/cosmos.staking.v1beta1.MsgDelegate"):
    return {"body": {"messages": [{"@type": kind, "delegator_address": delegator, "amount": {"denom": "udndr", "amount": "1"}}]}}


def genesis_doc(locked=None, team=TEAM, delegator=TREASURY, project=None, gen_txs=None):
    accounts = [{"@type": "/cosmos.auth.v1beta1.BaseAccount", "address": OTHER}]
    accounts += [vesting_stub(a) for a in (LOCKED if locked is None else locked)]
    if gen_txs is None:
        gen_txs = [delegate_tx(VALIDATOR, "/cosmos.staking.v1beta1.MsgCreateValidator"), delegate_tx(delegator)]
    return {"chain_id": CHAIN_ID,
            "app_state": {"auth": {"accounts": accounts},
                          "genutil": {"gen_txs": gen_txs},
                          "jobs": {"params": {"team_address": team}},
                          "emission": {"params": {"project_addresses": PROJECT if project is None else project}}}}


def write(tmp_path, doc, name="genesis.json"):
    p = tmp_path / name
    p.write_text(json.dumps(doc))
    return str(p)


@pytest.fixture()
def genesis(tmp_path):
    return write(tmp_path, genesis_doc())


class Chain:
    """A fabricated REST: `get(path, height)` of the reader, with a failure or a corruption per path fragment."""

    def __init__(self):
        self.total = TOTAL
        self.now = "2026-12-15T10:00:00.987654321Z"
        self.balance = {RESERVE: 3_000_000_000_400, TREASURY: 500_000_000_000, STARTUP: 890_000_000_000, TEAM: 499_000_000_007,
                        VALIDATOR: 99_000_000_000}
        self.delegated = {TREASURY: 1_500_000_000_000, STARTUP: 100_000_000_000, TEAM: 0, VALIDATOR: 600_000_000_000}
        self.unbonding = {TREASURY: 0, STARTUP: 3, TEAM: 0, VALIDATOR: 5}
        self.spendable = {TREASURY: 400_000_000_000, STARTUP: 200_000_000_000, TEAM: 100_000_000_007}
        self.delegated_vesting = {TREASURY: 1_500_000_000_000, STARTUP: 100_000_000_000, TEAM: 0}
        self.pools = {"reserve": 3_000_000_000_000, "work_pool": 100, "avail_pool": 200}
        self.pool = "2799000000123.900000000000000000"
        self.common_fund = 6501
        self.calls = []
        self.fail = {}          # path fragment -> exception or a function (path, doc) -> doc

    def get(self, path, height=None):
        self.calls.append((path, height))
        for frag, how in self.fail.items():
            if frag in path:
                if isinstance(how, Exception):
                    raise how
                return how(path, self._doc(path))
        return self._doc(path)

    def _account(self, addr):
        locked, n = VESTING[addr]
        return {"account": {"@type": cs.VESTING_TYPE, "start_time": str(START),
                            "base_vesting_account": {"base_account": {"address": addr}, "original_vesting": coin(locked),
                                                     "delegated_free": [],
                                                     "delegated_vesting": coin(self.delegated_vesting[addr]) if self.delegated_vesting[addr] else [],
                                                     "end_time": str(START + n * PERIOD)},
                            "vesting_periods": [{"length": str(ln), "amount": coin(v)} for ln, v in periods_of(locked, n)]}}

    def _doc(self, path):
        parts = path.split("?")[0].split("/")
        if path.startswith("/cosmos/base/tendermint/v1beta1/blocks/latest"):
            return {"block": {"header": {"chain_id": CHAIN_ID, "height": str(HEIGHT), "time": self.now}}}
        if path.startswith("/cosmos/bank/v1beta1/supply/by_denom"):
            return {"amount": {"denom": "udndr", "amount": str(self.total)}}
        if path.startswith("/cosmos/auth/v1beta1/module_accounts/emission"):
            return {"account": {"@type": "/cosmos.auth.v1beta1.ModuleAccount", "name": "emission",
                                "base_account": {"address": RESERVE}}}
        if path.startswith("/cosmos/auth/v1beta1/accounts/"):
            return self._account(parts[5])
        if path.startswith("/cosmos/distribution/v1beta1/community_pool"):
            return {"pool": [{"denom": "udndr", "amount": self.pool}]}
        if path.startswith("/cosmos/bank/v1beta1/balances/"):
            return {"balance": {"denom": "udndr", "amount": str(self.balance[parts[5]])}}
        if path.startswith("/cosmos/bank/v1beta1/spendable_balances/"):
            return {"balance": {"denom": "udndr", "amount": str(self.spendable[parts[5]])}}
        if path.startswith("/cosmos/staking/v1beta1/delegations/"):
            rows = [{"delegation": {}, "balance": {"denom": "udndr", "amount": str(self.delegated[parts[5]])}}]
            return {"delegation_responses": rows, "pagination": {"next_key": None, "total": "1"}}
        if "/unbonding_delegations" in path:
            entries = [{"balance": str(self.unbonding[parts[5]])}]
            return {"unbonding_responses": [{"entries": entries}], "pagination": {"next_key": None, "total": "1"}}
        if path.startswith("/dendra/emission/v1/pools"):
            d = {k: str(v) for k, v in self.pools.items()}
            d.update(security_distributed_total="0", work_paid_total="0", avail_paid_total="0")
            return d
        if path.startswith("/dendra/jobs/v1/pools"):
            return {"pools": {"miner_paid": "0", "validators": "0", "team": "0", "treasury": str(self.common_fund)}}
        raise AssertionError("an unexpected read: " + path)


def read(chain, genesis_path):
    return gp.read_pockets(chain.get, genesis_path)


def rows(out):
    return {r["pocket"]: r for r in out["pockets"]}


def expected_pockets(c):
    held = {a: c.balance[a] + c.delegated[a] + c.unbonding[a] for a in (TREASURY, STARTUP, VALIDATOR, TEAM)}
    return {"reserve": c.balance[RESERVE], "community": int(c.pool.split(".")[0]), "treasury": held[TREASURY],
            "startup": held[STARTUP], "validator": held[VALIDATOR], "team": held[TEAM]}


# ---- the six pockets and their sum ----------------------------------------------------------------------------------
def test_the_six_pockets_and_their_sum(genesis):
    c = Chain()
    out = read(c, genesis)
    assert "unread" not in out and "notes" not in out, out.get("unread")
    assert out["chain_id"] == CHAIN_ID and out["height"] == HEIGHT and out["block_time"] == c.now and out["denom"] == "udndr"
    assert out["total_supply_udndr"] == str(TOTAL)
    assert [r["pocket"] for r in out["pockets"]] == ["reserve", "community", "treasury", "startup", "validator", "team"]
    r, want = rows(out), expected_pockets(c)
    assert {k: int(v["total_udndr"]) for k, v in r.items()} == want
    assert (r["treasury"]["address"], r["startup"]["address"], r["validator"]["address"], r["team"]["address"]) == \
        (TREASURY, STARTUP, VALIDATOR, TEAM)
    assert r["reserve"]["address"] == RESERVE and "address" not in r["community"]
    assert (r["treasury"]["balance_udndr"], r["treasury"]["delegated_udndr"], r["treasury"]["unbonding_udndr"]) == \
        ("500000000000", "1500000000000", "0")
    assert r["community"]["community_pool_udndr"] == c.pool and r["community"]["total_udndr"] == "2799000000123"
    assert int(out["pockets_total_udndr"]) == sum(want.values())
    assert int(out["pockets_total_udndr"]) + int(out["outside_pockets_udndr"]) == TOTAL
    assert out["jobs_common_fund_udndr"] == "6501"
    # every term but the first is asked at the height the answer gives
    assert all(h == HEIGHT for p, h in c.calls if "blocks/latest" not in p) and len(c.calls) > 15


def test_every_part_of_a_pocket_moves_the_sum(genesis):
    c = Chain()
    base = int(read(c, genesis)["outside_pockets_udndr"])
    for i, (store, addr) in enumerate([(c.balance, VALIDATOR), (c.delegated, TEAM), (c.unbonding, TREASURY), (c.balance, RESERVE),
                                       (c.delegated, VALIDATOR), (c.unbonding, STARTUP)]):
        store[addr] += 10 ** i
    assert int(read(c, genesis)["outside_pockets_udndr"]) == base - 111111
    c.pool = "2799000000125.100000000000000000"
    assert int(read(c, genesis)["outside_pockets_udndr"]) == base - 111113


def test_the_emission_account_is_split_into_its_counters_and_what_is_left(genesis):
    c = Chain()
    out = read(c, genesis)
    split = rows(out)["reserve"]["emission_account"]
    assert split == {"reserve_udndr": "3000000000000", "work_pool_udndr": "100", "avail_pool_udndr": "200",
                     "judge_fees_and_unswept_udndr": "100"}
    c.balance[RESERVE] = 3_000_000_000_300              # exactly what the counters hold: nothing is left, and 0 is a figure
    assert rows(read(c, genesis))["reserve"]["emission_account"]["judge_fees_and_unswept_udndr"] == "0"
    c.balance[RESERVE] = 3_000_000_000_299              # less than the counters hold: the terms disagree
    out = read(c, genesis)
    assert rows(out)["reserve"]["emission_account"]["judge_fees_and_unswept_udndr"] == "?"
    assert out["outside_pockets_udndr"] == "?" and out["pockets_total_udndr"] == "?" and out["unread"]


def test_pockets_above_the_total_supply_are_unread(genesis):
    c = Chain()
    c.total = sum(expected_pockets(c).values()) - 1
    out = read(c, genesis)
    assert out["outside_pockets_udndr"] == "?" and out["pockets_total_udndr"] == "?" and out["unread"]
    c.total += 1
    assert read(c, genesis)["outside_pockets_udndr"] == "0"


def test_a_zero_supply_and_a_height_that_is_not_one_are_unread(genesis):
    c = Chain()
    c.total = 0
    out = read(c, genesis)
    assert out["total_supply_udndr"] == "?" and out["outside_pockets_udndr"] == "?"
    c = Chain()
    c.fail["blocks/latest"] = lambda p, d: {"block": {"header": {"chain_id": CHAIN_ID, "height": "0", "time": c.now}}}
    out = read(c, genesis)
    assert out["height"] == "?" and out["outside_pockets_udndr"] == "?" and len(c.calls) == 1
    assert [r["pocket"] for r in out["pockets"]] == list(gp.POCKETS)
    assert all(r["total_udndr"] == "?" for r in out["pockets"])


@pytest.mark.parametrize("bad", ["2026-13-01T00:00:00Z", "yesterday", "", None, 5])
def test_a_block_time_that_is_not_one_is_unread(genesis, bad):
    c = Chain()
    c.now = bad
    out = read(c, genesis)
    assert out["block_time"] == "?" and out["outside_pockets_udndr"] == "?"


# ---- the rule of the zero -------------------------------------------------------------------------------------------
FAILURES = [
    ("supply", "supply/by_denom", None),
    ("emission account", "module_accounts/emission", "reserve"),
    ("emission balance", "balances/" + RESERVE, "reserve"),
    ("emission counters", "dendra/emission/v1/pools", None),
    ("community pool", "community_pool", "community"),
    ("treasury balance", "balances/" + TREASURY, "treasury"),
    ("treasury delegations", "delegations/" + TREASURY, "treasury"),
    ("startup unbonding", "delegators/" + STARTUP + "/unbonding", "startup"),
    ("startup account", "auth/v1beta1/accounts/" + STARTUP, None),
    ("team spendable", "spendable_balances/" + TEAM, None),
    ("validator balance", "balances/" + VALIDATOR, "validator"),
    ("validator delegations", "delegations/" + VALIDATOR, "validator"),
    ("team balance", "balances/" + TEAM, "team"),
]


@pytest.mark.parametrize("label,frag,row", FAILURES, ids=[f[0] for f in FAILURES])
def test_an_unread_term_is_a_question_mark_never_a_partial_number(genesis, label, frag, row):
    c = Chain()
    c.fail[frag] = cs.Unread("down")
    out = read(c, genesis)
    assert out["outside_pockets_udndr"] == "?" and out["pockets_total_udndr"] == "?" and out["unread"]
    assert out["height"] == HEIGHT and len(out["pockets"]) == 6
    r = rows(out)
    if row:
        assert r[row]["total_udndr"] == "?"                   # never a zero in place of the unread pocket
    other = "team" if row != "team" else "startup"
    assert r[other]["total_udndr"] == str(expected_pockets(Chain())[other])     # what was read stays visible


def test_the_terms_of_a_pocket_that_were_read_stay_visible(genesis):
    c = Chain()
    c.fail["delegations/" + TREASURY] = cs.Unread("down")
    t = rows(read(c, genesis))["treasury"]
    assert t["balance_udndr"] == "500000000000" and t["delegated_udndr"] == "?" and t["total_udndr"] == "?"
    assert t["unbonding_udndr"] == "0"
    c = Chain()
    c.fail["dendra/emission/v1/pools"] = cs.Unread("down")
    res = rows(read(c, genesis))["reserve"]
    assert res["total_udndr"] == "3000000000400"
    assert set(res["emission_account"].values()) == {"?"}


BAD_AMOUNTS = ["-1", "+5", "1e5", "1.5", "", " 7", "0x10", "9" * 40, str(10 ** 30 + 1), None, 5, 5.0, True, ["5"], {"a": 1}]


def _set(doc, path, v):
    cur = doc
    for k in path[:-1]:
        cur = cur[k]
    cur[path[-1]] = v
    return doc


AMOUNT_PLACES = [
    ("supply/by_denom", ("amount", "amount")),
    ("balances/" + TREASURY, ("balance", "amount")),
    ("delegations/" + TREASURY, ("delegation_responses", 0, "balance", "amount")),
    ("delegators/" + STARTUP, ("unbonding_responses", 0, "entries", 0, "balance")),
    ("dendra/emission/v1/pools", ("reserve",)),
    ("dendra/emission/v1/pools", ("work_pool",)),
    ("dendra/emission/v1/pools", ("avail_pool",)),
    ("spendable_balances/" + TEAM, ("balance", "amount")),
    ("accounts/" + TEAM, ("account", "start_time")),
    ("accounts/" + TEAM, ("account", "base_vesting_account", "end_time")),
    ("accounts/" + TEAM, ("account", "base_vesting_account", "original_vesting", 0, "amount")),
    ("accounts/" + TREASURY, ("account", "base_vesting_account", "delegated_vesting", 0, "amount")),
    ("accounts/" + TEAM, ("account", "vesting_periods", 0, "length")),
    ("accounts/" + TEAM, ("account", "vesting_periods", 0, "amount", 0, "amount")),
]


@pytest.mark.parametrize("frag,path", AMOUNT_PLACES, ids=["%s:%s" % (f[:12], p[-1]) + str(i) for i, (f, p) in enumerate(AMOUNT_PLACES)])
@pytest.mark.parametrize("bad", BAD_AMOUNTS, ids=[repr(b)[:12] for b in BAD_AMOUNTS])
def test_a_malformed_amount_is_unread(genesis, bad, frag, path):
    c = Chain()
    c.fail[frag] = lambda p, d: _set(d, path, bad)
    out = read(c, genesis)
    assert out["outside_pockets_udndr"] == "?" and out["unread"]


@pytest.mark.parametrize("bad", ["-1.0", "1.", ".5", "1e3", "", None, 5, "9" * 40])
def test_a_malformed_community_pool_is_unread(genesis, bad):
    c = Chain()
    c.pool = bad
    out = read(c, genesis)
    assert out["outside_pockets_udndr"] == "?" and rows(out)["community"]["total_udndr"] == "?"
    assert rows(out)["community"]["community_pool_udndr"] == "?"


def test_a_community_pool_without_the_coin_holds_zero(genesis):
    c = Chain()
    c.fail["community_pool"] = lambda p, d: {"pool": []}
    out = read(c, genesis)
    assert rows(out)["community"]["total_udndr"] == "0" and "unread" not in out


def _drop(doc, path):
    cur = doc
    for k in path[:-1]:
        cur = cur[k]
    del cur[path[-1]]
    return doc


MISSING = [
    ("balances/" + TEAM, ("balance",)),
    ("dendra/emission/v1/pools", ("reserve",)),
    ("dendra/emission/v1/pools", ("work_pool",)),
    ("dendra/emission/v1/pools", ("avail_pool",)),
    ("community_pool", ("pool",)),
    ("spendable_balances/" + TEAM, ("balance", "amount")),
    ("accounts/" + TEAM, ("account",)),
    ("accounts/" + TEAM, ("account", "@type")),
    ("accounts/" + TEAM, ("account", "start_time")),
    ("accounts/" + TEAM, ("account", "base_vesting_account", "end_time")),
    ("accounts/" + TEAM, ("account", "base_vesting_account", "original_vesting")),
    ("accounts/" + TEAM, ("account", "base_vesting_account", "delegated_vesting")),
    ("accounts/" + TEAM, ("account", "vesting_periods")),
    ("accounts/" + TEAM, ("account", "base_vesting_account", "base_account")),
    ("blocks/latest", ("block", "header", "time")),
    ("blocks/latest", ("block", "header", "chain_id")),
]


@pytest.mark.parametrize("frag,path", MISSING, ids=[m[1][-1] + str(i) for i, m in enumerate(MISSING)])
def test_a_missing_field_is_unread_never_the_zero_of_its_type(genesis, frag, path):
    c = Chain()
    c.fail[frag] = lambda p, d: _drop(d, path)
    out = read(c, genesis)
    assert out["outside_pockets_udndr"] == "?" and out["unread"]


def test_another_denom_is_unread(genesis):
    for frag, path in [("balances/" + TEAM, ("balance", "denom")), ("spendable_balances/" + TEAM, ("balance", "denom")),
                       ("accounts/" + TEAM, ("account", "base_vesting_account", "original_vesting", 0, "denom")),
                       ("accounts/" + TEAM, ("account", "vesting_periods", 0, "amount", 0, "denom")),
                       ("accounts/" + TREASURY, ("account", "base_vesting_account", "delegated_vesting", 0, "denom")),
                       ("supply/by_denom", ("amount", "denom")), ("module_accounts/emission", ("account", "name"))]:
        c = Chain()
        c.fail[frag] = lambda p, d, path=path: _set(d, path, "uatom")
        assert read(c, genesis)["outside_pockets_udndr"] == "?", (frag, path)


def test_a_spendable_amount_above_the_balance_is_unread(genesis):
    c = Chain()
    c.spendable[TEAM] = c.balance[TEAM] + 1
    out = read(c, genesis)
    assert out["outside_pockets_udndr"] == "?" and rows(out)["team"]["vesting"]["spendable_udndr"] == "?"
    c.spendable[TEAM] = c.balance[TEAM]
    assert "unread" not in read(c, genesis)


# ---- the vesting of a locked pocket ---------------------------------------------------------------------------------
def at(t):
    return time.strftime("%Y-%m-%dT%H:%M:%S.5Z", time.gmtime(t))


def vest(genesis_path, t, who="treasury"):
    c = Chain()
    c.now = at(t)
    out = read(c, genesis_path)
    assert "unread" not in out, out.get("unread")
    return rows(out)[who]["vesting"]


def test_vesting_before_at_and_after_each_boundary(genesis):
    each = 66_666_666_666
    v = vest(genesis, START - 5)
    assert (v["original_udndr"], v["unlocked_udndr"], v["locked_udndr"]) == ("1600000000000", "0", "1600000000000")
    assert v["next_unlock_unix"] == START + PERIOD and v["next_unlock_udndr"] == str(each)
    assert (v["start_unix"], v["end_unix"], v["periods"]) == (START, START + 24 * PERIOD, 24)
    v = vest(genesis, START + PERIOD - 1)
    assert v["unlocked_udndr"] == "0"
    v = vest(genesis, START + PERIOD)                        # a period that has run its whole length is unlocked
    assert v["unlocked_udndr"] == str(each) and v["locked_udndr"] == str(1_600_000_000_000 - each)
    assert v["next_unlock_unix"] == START + 2 * PERIOD
    v = vest(genesis, START + 5 * PERIOD + DAY)
    assert v["unlocked_udndr"] == str(5 * each) and v["next_unlock_unix"] == START + 6 * PERIOD
    v = vest(genesis, START + 23 * PERIOD)
    assert v["unlocked_udndr"] == str(23 * each) and v["next_unlock_udndr"] == "66666666682"      # the remainder is last
    v = vest(genesis, START + 24 * PERIOD)
    assert (v["unlocked_udndr"], v["locked_udndr"], v["next_unlock_unix"], v["next_unlock_udndr"]) == ("1600000000000", "0", None, "0")
    v = vest(genesis, START + 40 * PERIOD)
    assert v["locked_udndr"] == "0"


def test_the_vesting_row_carries_what_the_chain_says_of_the_account(genesis):
    v = rows(read(Chain(), genesis))["treasury"]["vesting"]
    assert v["spendable_udndr"] == "400000000000" and v["delegated_vesting_udndr"] == "1500000000000"
    v = rows(read(Chain(), genesis))["team"]["vesting"]
    assert v["delegated_vesting_udndr"] == "0" and v["spendable_udndr"] == "100000000007" and v["periods"] == 12
    assert "vesting" not in rows(read(Chain(), genesis))["validator"]


BROKEN_ACCOUNTS = [
    ("a base account", lambda a: a.update({"@type": "/cosmos.auth.v1beta1.BaseAccount"})),
    ("a continuous vesting account", lambda a: a.update({"@type": "/cosmos.vesting.v1beta1.ContinuousVestingAccount"})),
    ("another address", lambda a: a["base_vesting_account"]["base_account"].update(address=OTHER)),
    ("no period", lambda a: a.update(vesting_periods=[])),
    ("periods that are not a list", lambda a: a.update(vesting_periods="x")),
    ("a period of no length", lambda a: a["vesting_periods"][0].update(length="0")),
    ("periods that hold less than the original", lambda a: a["vesting_periods"].__getitem__(0)["amount"][0].update(amount="1")),
    ("an end that is not the sum of the periods", lambda a: a["base_vesting_account"].update(end_time=str(START + 1))),
    ("two coins of one denom", lambda a: a["base_vesting_account"].update(original_vesting=coin(1) + coin(2))),
    ("a second coin beside the delegated one", lambda a: a["base_vesting_account"].update(delegated_vesting=coin(5) + coin(5, "uatom"))),
    ("a period of no length that keeps the end", lambda a: (a["vesting_periods"][0].update(length="0"),
                                                            a["base_vesting_account"].update(end_time=str(START + 11 * PERIOD)))),
    ("a coin list that is not one", lambda a: a["base_vesting_account"].update(delegated_vesting="0")),
    ("more delegated than ever locked", lambda a: a["base_vesting_account"].update(delegated_vesting=coin(400_000_000_001))),
]


@pytest.mark.parametrize("label,breaks", BROKEN_ACCOUNTS, ids=[b[0] for b in BROKEN_ACCOUNTS])
def test_an_account_that_is_not_the_one_the_genesis_writes_is_unread(genesis, label, breaks):
    c = Chain()

    def corrupt(path, doc):
        breaks(doc["account"])
        return doc
    c.fail["accounts/" + TEAM] = corrupt
    out = read(c, genesis)
    assert out["outside_pockets_udndr"] == "?" and out["unread"]
    assert rows(out)["team"]["vesting"] == "?"


# ---- the roles of the published genesis -----------------------------------------------------------------------------
BAD_GENESIS = [
    ("another chain", lambda g: g.update(chain_id="dendra-2")),
    ("no chain_id", lambda g: g.pop("chain_id")),
    ("two locked accounts", lambda g: g["app_state"]["auth"].update(accounts=[vesting_stub(a) for a in LOCKED[:2]])),
    ("no team address", lambda g: g["app_state"]["jobs"]["params"].pop("team_address")),
    ("a team address that is not locked", lambda g: g["app_state"]["jobs"]["params"].update(team_address=OTHER)),
    ("no gentx", lambda g: g["app_state"]["genutil"].update(gen_txs=[])),
    ("no genutil", lambda g: g["app_state"].pop("genutil")),
    ("gen_txs that are not a list", lambda g: g["app_state"]["genutil"].update(gen_txs={})),
    ("a gentx without messages", lambda g: g["app_state"]["genutil"].update(gen_txs=[{"body": {}}, delegate_tx(TREASURY)])),
    ("a delegation signed by no locked account", lambda g: g["app_state"]["genutil"].update(gen_txs=[delegate_tx(VALIDATOR)])),
    ("two delegating locked accounts", lambda g: g["app_state"]["genutil"].update(gen_txs=[delegate_tx(TREASURY), delegate_tx(STARTUP)])),
    ("a treasury that is the team", lambda g: g["app_state"]["genutil"].update(gen_txs=[delegate_tx(TEAM)])),
    ("a project list without the validator", lambda g: g["app_state"]["emission"]["params"].update(project_addresses=LOCKED)),
    ("no project list", lambda g: g["app_state"]["emission"]["params"].pop("project_addresses")),
]


@pytest.mark.parametrize("label,breaks", BAD_GENESIS, ids=[b[0] for b in BAD_GENESIS])
def test_a_genesis_that_does_not_tell_the_pockets_apart_is_unread(tmp_path, label, breaks):
    doc = genesis_doc()
    breaks(doc)
    c = Chain()
    out = read(c, write(tmp_path, doc))
    assert out["outside_pockets_udndr"] == "?" and out["unread"]
    r = rows(out)
    for name in ("treasury", "startup", "validator", "team"):
        assert r[name]["address"] == "?" and r[name]["total_udndr"] == "?", name
    assert not [p for p, h in c.calls if "/balances/" in p and RESERVE not in p]
    assert r["reserve"]["total_udndr"] == "3000000000400" and r["community"]["total_udndr"] == "2799000000123"


def test_only_a_delegation_of_a_locked_account_names_the_treasury(tmp_path):
    undelegation = delegate_tx(STARTUP, "/cosmos.staking.v1beta1.MsgUndelegate")
    doc = genesis_doc(gen_txs=[delegate_tx(VALIDATOR), undelegation, delegate_tx(TREASURY)])
    r = rows(read(Chain(), write(tmp_path, doc)))
    assert (r["treasury"]["address"], r["startup"]["address"]) == (TREASURY, STARTUP)


def test_a_delegation_twice_signed_by_the_treasury_still_names_it(tmp_path):
    doc = genesis_doc(gen_txs=[delegate_tx(TREASURY), delegate_tx(TREASURY)])
    assert rows(read(Chain(), write(tmp_path, doc)))["treasury"]["address"] == TREASURY


@pytest.mark.parametrize("path", [None, "", "/nonexistent/genesis.json"])
def test_no_genesis_is_unread(path):
    out = read(Chain(), path)
    assert out["outside_pockets_udndr"] == "?" and rows(out)["treasury"]["address"] == "?"


# ---- the common fund, beside the sum --------------------------------------------------------------------------------
def test_an_unread_common_fund_is_a_note_never_a_question_mark_of_the_sum(genesis):
    for how in (cs.Unread("/dendra/jobs/v1/pools: HTTPError: 404"), lambda p, d: {"pools": {}}, lambda p, d: {},
                lambda p, d: {"pools": {"treasury": "-1"}}):
        c = Chain()
        c.fail["dendra/jobs/v1/pools"] = how
        out = read(c, genesis)
        assert out["jobs_common_fund_udndr"] == "?" and out["notes"] and "unread" not in out
        assert out["outside_pockets_udndr"] != "?"
    c = Chain()
    c.common_fund = 0
    assert read(c, genesis)["jobs_common_fund_udndr"] == "0"


# ---- the service and the route --------------------------------------------------------------------------------------
def test_the_service_reads_once_per_window_and_says_503_for_a_question_mark(genesis):
    c, now = Chain(), [1000.0]
    svc = gp.PocketsService(c.get, genesis, ttl=15, clock=lambda: now[0])
    code, body = svc.answer()
    n = len(c.calls)
    assert code == 200 and json.loads(body)["outside_pockets_udndr"] != "?"
    now[0] += 14.9
    assert svc.answer() == (code, body) and len(c.calls) == n
    c.fail["supply/by_denom"] = cs.Unread("down")
    now[0] += 0.1
    code, body = svc.answer()
    n = len(c.calls)
    assert code == 503 and json.loads(body)["outside_pockets_udndr"] == "?"
    c.fail.clear()
    now[0] += 5
    assert svc.answer()[0] == 503 and len(c.calls) == n          # a failed read is kept for the window too
    now[0] += 10
    assert svc.answer()[0] == 200


def test_the_service_reads_one_at_a_time(genesis):
    c, seen = Chain(), []
    plain = c.get

    def slow(path, height=None):
        if "blocks/latest" in path:
            seen.append(path)
            time.sleep(0.05)
        return plain(path, height)
    svc = gp.PocketsService(slow, genesis, ttl=60)
    threads = [threading.Thread(target=svc.answer) for _ in range(5)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    assert len(seen) == 1


def test_the_route_serves_the_pockets_with_their_status(genesis, monkeypatch):
    tp = importlib.import_module("the_proof")
    c = Chain()
    svc = gp.PocketsService(c.get, genesis, ttl=60)
    monkeypatch.setattr(tp, "pockets_service", lambda: svc)
    srv = ThreadingHTTPServer(("127.0.0.1", 0), tp.Handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    base = "http://127.0.0.1:%d" % srv.server_address[1]
    try:
        with urlopen(base + "/pockets") as r:
            assert r.status == 200 and r.headers["Content-Type"] == "application/json"
            doc = json.loads(r.read())
        assert doc["height"] == HEIGHT and len(doc["pockets"]) == 6
        with urlopen(base + "/pockets?x=1") as r:
            assert r.status == 200
        with pytest.raises(HTTPError) as e:
            urlopen(base + "/pockets/other")
        assert e.value.code == 404
        c.fail["supply/by_denom"] = cs.Unread("down")
        svc2 = gp.PocketsService(c.get, genesis, ttl=60)
        monkeypatch.setattr(tp, "pockets_service", lambda: svc2)
        with pytest.raises(HTTPError) as e:
            urlopen(base + "/pockets")
        assert e.value.code == 503 and json.loads(e.value.read())["outside_pockets_udndr"] == "?"
    finally:
        srv.shutdown()
        srv.server_close()


def test_the_proof_service_builds_one_reader_from_its_genesis_variable(monkeypatch):
    tp = importlib.import_module("the_proof")
    monkeypatch.setattr(tp, "_POCKETS", {"service": None})
    monkeypatch.setattr(tp, "SUPPLY_GENESIS", "/nonexistent/genesis.json")
    one = tp.pockets_service()
    assert isinstance(one, gp.PocketsService) and tp.pockets_service() is one
    assert one._genesis == "/nonexistent/genesis.json" and one._ttl == tp.SUPPLY_TTL_S

"""The six pockets of the genesis, read on the chain at one height and returned with that height (G137).

    total supply = reserve + community + treasury + startup + validator + team + what is outside the pockets

Every term is read on chain, pinned to a single block height (the `x-cosmos-block-height` header, which the node must echo
back), by the reader of circulating_supply.py and under its rule of the zero: a term that cannot be read is `"?"`, never a
zero and never a partial number. The sum and what is outside the pockets are computed only when every term was read.

The pockets, and where each term comes from (chain/app/genesis_mainnet.go::moduleHeldPockets, ::vestingPockets,
::projectPocketRoles):
  - reserve    the emission module account: its whole balance, split by the counters of x/emission
               (`/dendra/emission/v1/pools`: the reserve, the work pool and the availability pool released and not yet
               paid) and what is left of the balance, which is the judges' fees waiting to be paid and anything received
               and not yet moved into the reserve (no query separates the two);
  - community  the community pool of x/distribution. It is not an account of its own, and it also receives the community
               tax and whatever is sent to it, so it moves after genesis;
  - treasury, startup, team
               periodic vesting accounts: balance, delegated and unbonding, each read, and the schedule the account
               carries on chain, evaluated at the block time of the answer. What it may spend is asked to x/bank;
  - validator  the project's validator account: balance, delegated and unbonding.
Rewards that a delegation has earned and not withdrawn are held by x/distribution, so they are outside the pockets.

Which address is which pocket comes from the published genesis, which must carry the chain_id the node serves: the team is
`app_state.jobs.params.team_address`, the validator is the one project address that is not a locked account, the treasury
is the locked account that signed a delegation for genesis (`app_state.genutil.gen_txs`), and the startup pocket is the
locked account that is left. A genesis that does not tell the four apart is `?`.

Reported beside the sum and not part of it: the common fund of x/jobs (`/dendra/jobs/v1/pools`, field `treasury`). Unread,
it is a note and a `?` of that field only.

The route (`GET /pockets` of the_proof.py) serves the answer of `PocketsService.answer()`, read at most once per `ttl`.
"""
from __future__ import annotations

import calendar
import json
import threading
import time

import circulating_supply as cs
from circulating_supply import UNREAD, Unread

POCKETS = ("reserve", "community", "treasury", "startup", "validator", "team")
LOCKED_POCKETS = ("treasury", "startup", "team")
DELEGATE_MSG = "/cosmos.staking.v1beta1.MsgDelegate"
HELD_BY = {"reserve": "the emission module account", "community": "the community pool of x/distribution",
           "treasury": "a periodic vesting account", "startup": "a periodic vesting account",
           "validator": "an account", "team": "a periodic vesting account"}
SPLIT = ("reserve_udndr", "work_pool_udndr", "avail_pool_udndr", "judge_fees_and_unswept_udndr")
METHOD = ("total supply = the six pockets + what is outside them. The reserve pocket is the whole balance of the emission "
          "module account; the community pocket is the whole part of the community pool; every other pocket is its "
          "balance plus what it has delegated and what it has unbonding. Rewards not withdrawn are held by "
          "x/distribution and count outside the pockets. Every term is read at the height given, and the sum is given "
          "only when every term was read. The common fund of x/jobs is reported beside the sum.")


def _blank(pocket):
    row = {"pocket": pocket, "held_by": HELD_BY[pocket], "total_udndr": UNREAD}
    if pocket == "community":
        row["community_pool_udndr"] = UNREAD
        return row
    row["address"] = UNREAD
    row["balance_udndr"] = UNREAD
    if pocket == "reserve":
        row["emission_account"] = {k: UNREAD for k in SPLIT}
        return row
    row["delegated_udndr"] = UNREAD
    row["unbonding_udndr"] = UNREAD
    if pocket in LOCKED_POCKETS:
        row["vesting"] = UNREAD
    return row


def roles(genesis_path, chain_id):
    """{pocket: address} for the four pockets that are accounts of the published genesis, or Unread."""
    if not genesis_path:
        raise Unread("no published genesis is configured (the addresses of the pockets come from it)")
    served = cs.genesis_chain_id(genesis_path)
    if served != chain_id:
        raise Unread("the published genesis is the chain %r, the node serves %r" % (served, chain_id))
    locked = cs.locked_accounts(genesis_path)
    validator = cs.validator_pocket_address(genesis_path, locked)
    try:
        with open(genesis_path, encoding="utf-8") as f:
            doc = json.load(f)
    except (OSError, ValueError) as e:
        raise Unread("the published genesis cannot be read: %s: %s" % (type(e).__name__, e)) from e
    team = cs._field(doc, ("app_state", "jobs", "params", "team_address"), "the published genesis")
    if team not in locked:
        raise Unread("the published genesis: jobs.params.team_address is not one of the locked accounts")
    txs = cs._field(doc, ("app_state", "genutil", "gen_txs"), "the published genesis")
    if not isinstance(txs, list):
        raise Unread("the published genesis: genutil.gen_txs is not a list")
    signers = set()
    for tx in txs:
        messages = cs._field(tx, ("body", "messages"), "a genesis transaction")
        if not isinstance(messages, list):
            raise Unread("a genesis transaction: its messages are not a list")
        for m in messages:
            if isinstance(m, dict) and m.get("@type") == DELEGATE_MSG:
                who = cs._field(m, ("delegator_address",), "a genesis delegation")
                if who in locked:
                    signers.add(who)
    if len(signers) != 1:
        raise Unread("%d locked accounts delegate at genesis; the treasury is told by being the only one" % len(signers))
    treasury = signers.pop()
    if treasury == team:
        raise Unread("the only locked account that delegates at genesis is the team: the treasury cannot be told")
    startup = next(a for a in locked if a not in (treasury, team))    # three distinct locked accounts: one is left
    return {"treasury": treasury, "startup": startup, "validator": validator, "team": team}


def _coins(v, what):
    """The udndr amount of a coin list as the chain writes it: an empty list holds nothing; any other shape is Unread."""
    if not isinstance(v, list) or len(v) > 1:
        raise Unread("%s is not a list of at most one coin" % what)
    if not v:
        return 0
    if cs._field(v[0], ("denom",), what) != cs.DENOM:
        raise Unread("%s is not in %s" % (what, cs.DENOM))
    return cs.amount(cs._field(v[0], ("amount",), what), what)


def vesting_schedule(get, addr, height, now):
    """The schedule of a periodic vesting account at the block time `now` (Unix seconds): a period is unlocked once its
    whole length has run, as x/auth/vesting counts it. Unread when the account is of another type or does not add up."""
    what = "the vesting account " + addr
    d = get("/cosmos/auth/v1beta1/accounts/%s" % addr, height)
    account = cs._field(d, ("account",), what)
    if cs._field(account, ("@type",), what) != cs.VESTING_TYPE:
        raise Unread("%s is not a periodic vesting account on chain" % what)
    base = cs._field(account, ("base_vesting_account",), what)
    if cs._field(base, ("base_account", "address"), what) != addr:
        raise Unread("%s: the answer is about another address" % what)
    original = _coins(cs._field(base, ("original_vesting",), what), what + ", original vesting")
    delegated = _coins(cs._field(base, ("delegated_vesting",), what), what + ", delegated vesting")
    start = cs.amount(cs._field(account, ("start_time",), what), what + ", start time")
    end = cs.amount(cs._field(base, ("end_time",), what), what + ", end time")
    periods = cs._field(account, ("vesting_periods",), what)
    if not isinstance(periods, list) or not periods:
        raise Unread("%s has no list of periods" % what)
    clock, total, unlocked, coming = start, 0, 0, None
    for p in periods:
        length = cs.amount(cs._field(p, ("length",), what), what + ", a period length")
        if length <= 0:
            raise Unread("%s: a period has no length" % what)
        value = _coins(cs._field(p, ("amount",), what), what + ", a period amount")
        clock += length
        total += value
        if clock <= now:
            unlocked += value
        elif coming is None:
            coming = (clock, value)
    if total != original:
        raise Unread("%s: its periods hold %d, its original vesting is %d" % (what, total, original))
    if clock != end:
        raise Unread("%s: its periods end at %d, the account says %d" % (what, clock, end))
    if delegated > original:
        raise Unread("%s: more delegated vesting than was ever vesting" % what)
    return {"original_udndr": str(original), "unlocked_udndr": str(unlocked), "locked_udndr": str(original - unlocked),
            "delegated_vesting_udndr": str(delegated), "start_unix": start, "end_unix": end, "periods": len(periods),
            "next_unlock_unix": None if coming is None else coming[0],
            "next_unlock_udndr": "0" if coming is None else str(coming[1])}


def _spendable(get, addr, height):
    what = "the spendable balance of " + addr
    d = get("/cosmos/bank/v1beta1/spendable_balances/%s/by_denom?denom=%s" % (addr, cs.DENOM), height)
    if cs._field(d, ("balance", "denom"), what) != cs.DENOM:
        raise Unread("%s is not in %s" % (what, cs.DENOM))
    return cs.amount(cs._field(d, ("balance", "amount"), what), what)


def _total_supply(get, height):
    d = get("/cosmos/bank/v1beta1/supply/by_denom?denom=%s" % cs.DENOM, height)
    if cs._field(d, ("amount", "denom"), "total supply") != cs.DENOM:
        raise Unread("total supply is not in %s" % cs.DENOM)
    n = cs.amount(cs._field(d, ("amount", "amount"), "total supply"), "total supply")
    if n == 0:
        raise Unread("total supply: it is zero, which no chain of this network holds")
    return n


def _block(block):
    """(height, block time as written, block time in Unix seconds, chain_id) of the latest block, or Unread."""
    height, written, chain_id = cs.block_header(block)
    try:
        seconds = calendar.timegm(time.strptime(written[:19], "%Y-%m-%dT%H:%M:%S"))
    except ValueError as e:
        raise Unread("the latest block has no UTC time: %r" % (written,)) from e
    return height, written, seconds, chain_id


def read_pockets(get, genesis_path):
    """The answer as a dict. Never raises: a term that could not be read is `"?"` and `unread` names why; the terms that
    were read stay in the answer. The six rows are always there, in the order of POCKETS."""
    unread, notes = [], []
    rows = {p: _blank(p) for p in POCKETS}
    out = {"denom": cs.DENOM, "chain_id": UNREAD, "height": UNREAD, "block_time": UNREAD, "total_supply_udndr": UNREAD,
           "pockets": [rows[p] for p in POCKETS], "pockets_total_udndr": UNREAD, "outside_pockets_udndr": UNREAD,
           "jobs_common_fund_udndr": UNREAD, "method": METHOD}

    def step(label, fn):
        try:
            return fn()
        except Unread as e:
            unread.append("%s: %s" % (label, e))
            return None

    head = step("height", lambda: _block(get("/cosmos/base/tendermint/v1beta1/blocks/latest")))
    if head is None:
        out["unread"] = unread
        return out
    height, out["block_time"], now, chain_id = head
    out["height"], out["chain_id"] = height, chain_id
    total = step("total supply", lambda: _total_supply(get, height))
    if total is not None:
        out["total_supply_udndr"] = str(total)
    totals = {}

    # the reserve pocket
    row = rows["reserve"]
    addr = step("reserve", lambda: cs.reserve_address(get, height))
    balance = None
    if addr is not None:
        row["address"] = addr
        balance = step("reserve", lambda: cs._balance(get, addr, height))
    if balance is not None:
        row["balance_udndr"] = row["total_udndr"] = str(balance)
        totals["reserve"] = balance

    def counters():
        d = get("/dendra/emission/v1/pools", height)
        return [cs.amount(cs._field(d, (k,), "the emission counters"), "the emission counter " + k)
                for k in ("reserve", "work_pool", "avail_pool")]

    held = step("emission counters", counters)
    if held is not None:
        split = row["emission_account"]
        for key, value in zip(SPLIT, held):
            split[key] = str(value)
        if balance is not None:
            if sum(held) > balance:
                unread.append("emission counters: they hold %d, more than the %d of the module account" % (sum(held), balance))
            else:
                split["judge_fees_and_unswept_udndr"] = str(balance - sum(held))

    # the community pocket
    pool = step("community", lambda: cs._community_pool(get, height))
    if pool is not None:
        whole = pool.split(".")[0]
        rows["community"]["community_pool_udndr"] = pool
        rows["community"]["total_udndr"] = str(int(whole))
        totals["community"] = int(whole)

    # the four pockets that are accounts
    who = step("addresses of the pockets", lambda: roles(genesis_path, chain_id))
    for name in ("treasury", "startup", "validator", "team"):
        if who is None:
            break
        row, addr = rows[name], who[name]
        row["address"] = addr
        parts = []
        for key, fn in (("balance_udndr", cs._balance), ("delegated_udndr", cs._delegated), ("unbonding_udndr", cs._unbonding)):
            value = step(name, lambda fn=fn, addr=addr: fn(get, addr, height))
            if value is not None:
                row[key] = str(value)
                parts.append(value)
        if len(parts) == 3:
            totals[name] = sum(parts)
            row["total_udndr"] = str(totals[name])
        if name in LOCKED_POCKETS:
            schedule = step(name, lambda addr=addr: vesting_schedule(get, addr, height, now))
            if schedule is None:
                continue
            row["vesting"] = schedule
            spendable = step(name, lambda addr=addr: _spendable(get, addr, height))
            schedule["spendable_udndr"] = UNREAD
            if spendable is not None:
                if row["balance_udndr"] != UNREAD and spendable > int(row["balance_udndr"]):
                    unread.append("%s: it may spend %d, more than its balance %s" % (name, spendable, row["balance_udndr"]))
                else:
                    schedule["spendable_udndr"] = str(spendable)

    try:
        d = get("/dendra/jobs/v1/pools", height)
        out["jobs_common_fund_udndr"] = str(cs.amount(cs._field(d, ("pools", "treasury"), "the common fund"), "the common fund"))
    except Unread as e:
        notes.append("common fund: %s" % e)

    if not unread:
        held_by_pockets = sum(totals[p] for p in POCKETS)
        if held_by_pockets > total:
            unread.append("the pockets hold %d, more than the total supply %d: the terms disagree" % (held_by_pockets, total))
        else:
            out["pockets_total_udndr"] = str(held_by_pockets)
            out["outside_pockets_udndr"] = str(total - held_by_pockets)
    if unread:
        out["unread"] = unread
    if notes:
        out["notes"] = notes
    return out


class PocketsService:
    """The answer, read at most once per `ttl` seconds, one read at a time, the same answer to every request inside the
    window. A failed read is kept for the window too."""

    def __init__(self, get, genesis_path, ttl=15.0, clock=time.monotonic):
        self._get, self._genesis, self._ttl, self._clock = get, genesis_path, ttl, clock
        self._lock = threading.Lock()
        self._read_at, self._answer = None, None

    def answer(self):
        """(HTTP status, JSON bytes): 200 with the sum, 503 when any term is `?`."""
        with self._lock:
            now = self._clock()
            if self._answer is None or now - self._read_at >= self._ttl:
                doc = read_pockets(self._get, self._genesis)
                status = 200 if doc["outside_pockets_udndr"] != UNREAD else 503
                self._answer = (status, json.dumps(doc, sort_keys=True, separators=(",", ":")).encode("utf-8"))
                self._read_at = now
            return self._answer

"""The circulating supply of the DNDR, read on the chain at one height and returned with that height (G54).

    circulating = total supply - the emission account - the project pockets of the published genesis

Every term is read on chain, pinned to a single block height (the `x-cosmos-block-height` header, which the node must echo
back: an answer that does not confirm the height is an unread term), and every term is returned with the answer, so
a reader can redo the subtraction. A term that cannot be read makes the figure `"?"`: never a partial number, never
a zero in place of an unread account (rule of the zero: a read failure is `?`, a missing field is `?`, a number is
parsed as a decimal integer in 0 < n <= CAP).

What is subtracted, and where each term comes from:
  - total supply        `/cosmos/bank/v1beta1/supply/by_denom?denom=udndr`;
  - the emission account the whole balance of the emission module account (`/cosmos/auth/v1beta1/module_accounts/emission`,
                        then its bank balance). It holds the reserve, and also the pools the emission code has released
                        and not yet paid and the fees of the judges (chain/x/emission/keeper/epoch.go); none of
                        it is spendable by a key;
  - the project pockets the periodic vesting accounts of the published genesis (`app_state.auth.accounts`), which
                        are the treasury, startup and team pockets and nothing else
                        (chain/app/genesis_mainnet.go::vestingPockets, ::vestingPocketAccount). Each is
                        subtracted whole: its balance, what it has delegated and what it has unbonding, even the part
                        that has vested or was never locked, and the team pocket also receives the team share of the
                        job fees. A genesis that lists any other number of them is refused (`?`): the list and the code
                        disagree, and a genesis whose chain_id is not the one the node serves is refused too.
What is reported beside the figure and not subtracted (the owner's decision R258), each with its own `?` and a note
when it cannot be read, never a `?` of the figure:
  - the community pool  `/cosmos/distribution/v1beta1/community_pool`, spent only by a governance vote;
  - the validator pocket the project's validator account: the one address of `app_state.emission.params.project_addresses`
                        of the published genesis that is not a locked account (genesis_mainnet.go::projectPocketRoles
                        and ::crossCheckParams: the list is the validator, treasury, startup and team pockets). It
                        bonds at genesis by its gentx and does not vest; it is reported whole (balance, delegated,
                        unbonding), as a project pocket would be.

The route (`GET /supply` of the_proof.py) serves the answer of `SupplyService.answer()`, read at most once per `ttl`.
"""
from __future__ import annotations

import json
import re
import threading
import time
import urllib.error
import urllib.request

DENOM = "udndr"
CAP = 10 ** 30                       # no amount of the chain comes near it; a number past it is not an amount
EXPECTED_LOCKED = 3                  # chain/app/genesis_mainnet.go::vestingPockets: treasury, startup, team
EXPECTED_PROJECT = 4                 # chain/app/genesis_mainnet.go::projectPocketRoles: validator and the three above
RESERVE_MODULE = "emission"          # the reserve pocket: moduleHeldPockets[PocketReserve]
VESTING_TYPE = "/cosmos.vesting.v1beta1.PeriodicVestingAccount"
PIN_HEADERS = ("Grpc-Metadata-X-Cosmos-Block-Height", "x-cosmos-block-height")
_ADDRESS = re.compile(r"dendra1[0-9a-z]{38,58}\Z")
_UINT = re.compile(r"[0-9]{1,31}\Z")
_DEC = re.compile(r"[0-9]{1,31}(\.[0-9]{1,18})?\Z")
_MAX_ANSWER = 4 * 1024 * 1024
UNREAD = "?"
# What the node answers (cosmos-sdk code 26) to a read pinned at a height its block store already announces and its
# application has not committed yet, and how long such a read is asked again.
NOT_COMMITTED = "cannot query with height in the future"
NOT_COMMITTED_WAIT_S = 2.0
NOT_COMMITTED_PAUSE_S = 0.1


class Unread(Exception):
    """A term that could not be read, or whose answer is not what the chain says: the figure is `?`."""


def amount(v, what):
    """A decimal integer string in 0 <= n <= CAP, or Unread. `what` names the term in the reason."""
    if isinstance(v, str) and _UINT.match(v) and int(v) <= CAP:
        return int(v)
    raise Unread("%s is not an amount: %r" % (what, v if isinstance(v, (str, int, float, type(None))) else type(v).__name__))


def _field(doc, path, what):
    cur = doc
    for k in path:
        if not isinstance(cur, dict) or k not in cur:
            raise Unread("%s: the answer has no %s" % (what, ".".join(path)))
        cur = cur[k]
    return cur


def _not_committed(error):
    """True when an HTTP error says that the height asked is not committed yet."""
    if error.code != 500:
        return False
    try:
        return NOT_COMMITTED in error.read(4096).decode("utf-8", "replace")
    except Exception:  # noqa: BLE001  an error answer that cannot be read is not that answer
        return False


def make_get(base, timeout=10.0):
    """A reader of the node's REST: `get(path, height=None)` returns the JSON object, or raises Unread. A redirect is
    refused (it could point at another host), the answer is bounded in size and in time, and when a height is
    asked the answer must say it was read at that height. The latest height is announced a moment before its state is
    committed: a read pinned there is asked again, for NOT_COMMITTED_WAIT_S at most, when the node answers that it is
    not committed yet, and in no other case."""
    class _NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, req, fp, code, msg, headers, newurl):
            raise urllib.error.HTTPError(req.full_url, code, "redirect refused", headers, fp)

    opener = urllib.request.build_opener(_NoRedirect)

    def get(path, height=None):
        if not base:
            raise Unread("no REST address of the chain is configured")
        headers = {"Accept": "application/json"}
        if height is not None:
            headers["x-cosmos-block-height"] = str(height)
        deadline = time.monotonic() + 3 * timeout
        last_ask = time.monotonic() + NOT_COMMITTED_WAIT_S
        while True:
            try:
                with opener.open(urllib.request.Request(base + path, headers=headers), timeout=timeout) as r:
                    chunks, total = [], 0
                    while True:
                        if time.monotonic() > deadline:
                            raise TimeoutError("answer not complete before the deadline")
                        b = r.read(65536)
                        if not b:
                            break
                        chunks.append(b)
                        total += len(b)
                        if total > _MAX_ANSWER:
                            raise ValueError("answer larger than 4 MiB")
                    seen = next((r.headers.get(h) for h in PIN_HEADERS if r.headers.get(h)), None)
                    status = r.status
                doc = json.loads(b"".join(chunks).decode("utf-8"))
                break
            except Unread:
                raise
            except Exception as e:  # noqa: BLE001  any failure of the read is an unread term
                if (height is not None and isinstance(e, urllib.error.HTTPError) and time.monotonic() < last_ask
                        and _not_committed(e)):
                    time.sleep(NOT_COMMITTED_PAUSE_S)
                    continue
                raise Unread("%s: %s: %s" % (path.split("?")[0], type(e).__name__, e)) from e
        if status != 200 or not isinstance(doc, dict):
            raise Unread("%s: HTTP %s or not a JSON object" % (path.split("?")[0], status))
        if height is not None and seen != str(height):
            raise Unread("%s: asked at height %d, the node answered at %r" % (path.split("?")[0], height, seen))
        return doc
    return get


def locked_accounts(genesis_path):
    """The addresses of the periodic vesting accounts of the published genesis, in file order, or Unread."""
    if not genesis_path:
        raise Unread("no published genesis is configured (the locked accounts come from it)")
    try:
        with open(genesis_path, encoding="utf-8") as f:
            doc = json.load(f)
    except (OSError, ValueError) as e:
        raise Unread("the published genesis cannot be read: %s: %s" % (type(e).__name__, e)) from e
    accounts = _field(doc, ("app_state", "auth", "accounts"), "the published genesis")
    if not isinstance(accounts, list):
        raise Unread("the published genesis: auth.accounts is not a list")
    out = []
    for a in accounts:
        if isinstance(a, dict) and a.get("@type") == VESTING_TYPE:
            addr = _field(a, ("base_vesting_account", "base_account", "address"), "a vesting account of the genesis")
            if not isinstance(addr, str) or not _ADDRESS.match(addr):
                raise Unread("a vesting account of the genesis has no valid address: %r" % (addr,))
            out.append(addr)
    if len(out) != EXPECTED_LOCKED or len(set(out)) != len(out):
        raise Unread("the published genesis lists %d locked account(s), the code writes exactly %d distinct (genesis_mainnet.go::vestingPockets)"
                     % (len(out), EXPECTED_LOCKED))
    return out


def genesis_chain_id(genesis_path):
    """The chain_id of the published genesis, or Unread."""
    try:
        with open(genesis_path, encoding="utf-8") as f:
            doc = json.load(f)
    except (OSError, ValueError) as e:
        raise Unread("the published genesis cannot be read: %s: %s" % (type(e).__name__, e)) from e
    cid = _field(doc, ("chain_id",), "the published genesis")
    if not (isinstance(cid, str) and cid):
        raise Unread("the published genesis has no chain_id: %r" % (cid,))
    return cid


def validator_pocket_address(genesis_path, locked):
    """The validator pocket of the project: the one address of `emission.params.project_addresses` of the published
    genesis that is not one of the `locked` accounts, or Unread. The list must be four distinct addresses that hold
    every locked account (genesis_mainnet.go::crossCheckParams writes exactly the four project pockets)."""
    try:
        with open(genesis_path, encoding="utf-8") as f:
            doc = json.load(f)
    except (OSError, ValueError) as e:
        raise Unread("the published genesis cannot be read: %s: %s" % (type(e).__name__, e)) from e
    addrs = _field(doc, ("app_state", "emission", "params", "project_addresses"), "the published genesis")
    if not isinstance(addrs, list) or not all(isinstance(a, str) and _ADDRESS.match(a) for a in addrs):
        raise Unread("the published genesis: emission.params.project_addresses is not a list of addresses")
    rest = [a for a in addrs if a not in locked]
    if len(addrs) != EXPECTED_PROJECT or len(set(addrs)) != len(addrs) or len(rest) != 1:
        raise Unread("the published genesis lists %d project address(es), %d of them not locked; the code writes %d "
                     "distinct, one of them the validator pocket (genesis_mainnet.go::projectPocketRoles)"
                     % (len(addrs), len(rest), EXPECTED_PROJECT))
    return rest[0]


def _balance(get, addr, height):
    d = get("/cosmos/bank/v1beta1/balances/%s/by_denom?denom=%s" % (addr, DENOM), height)
    if _field(d, ("balance", "denom"), "balance of " + addr) != DENOM:
        raise Unread("balance of %s is not in %s" % (addr, DENOM))
    return amount(_field(d, ("balance", "amount"), "balance of " + addr), "balance of " + addr)


def _delegated(get, addr, height):
    d = get("/cosmos/staking/v1beta1/delegations/%s?pagination.limit=1000" % addr, height)
    page = _field(d, ("pagination",), "delegations of " + addr)
    if not isinstance(page, dict) or page.get("next_key"):
        raise Unread("delegations of %s do not fit one page: the sum would be partial" % addr)
    rows = _field(d, ("delegation_responses",), "delegations of " + addr)
    if not isinstance(rows, list):
        raise Unread("delegations of %s: not a list" % addr)
    total = 0
    for r in rows:
        if _field(r, ("balance", "denom"), "a delegation of " + addr) != DENOM:
            raise Unread("a delegation of %s is not in %s" % (addr, DENOM))
        total += amount(_field(r, ("balance", "amount"), "a delegation of " + addr), "a delegation of " + addr)
    return total


def _unbonding(get, addr, height):
    d = get("/cosmos/staking/v1beta1/delegators/%s/unbonding_delegations?pagination.limit=1000" % addr, height)
    page = _field(d, ("pagination",), "unbonding of " + addr)
    if not isinstance(page, dict) or page.get("next_key"):
        raise Unread("unbonding of %s does not fit one page: the sum would be partial" % addr)
    rows = _field(d, ("unbonding_responses",), "unbonding of " + addr)
    if not isinstance(rows, list):
        raise Unread("unbonding of %s: not a list" % addr)
    total = 0
    for r in rows:
        entries = _field(r, ("entries",), "an unbonding of " + addr)
        if not isinstance(entries, list):
            raise Unread("an unbonding of %s: entries is not a list" % addr)
        for e in entries:
            total += amount(_field(e, ("balance",), "an unbonding entry of " + addr), "an unbonding entry of " + addr)
    return total


def _community_pool(get, height):
    d = get("/cosmos/distribution/v1beta1/community_pool", height)
    pool = _field(d, ("pool",), "the community pool")
    if not isinstance(pool, list):
        raise Unread("the community pool: not a list")
    for c in pool:
        if _field(c, ("denom",), "the community pool") == DENOM:
            v = _field(c, ("amount",), "the community pool")
            if not (isinstance(v, str) and _DEC.match(v)):
                raise Unread("the community pool amount is not a decimal: %r" % (v,))
            return v
    return "0"          # a pool that holds no udndr says so by holding no coin of it


def block_header(block):
    """(height, time, chain_id) of the latest block as the node answered it, or Unread."""
    h = _field(block, ("block", "header", "height"), "the latest block")
    if not (isinstance(h, str) and _UINT.match(h) and int(h) > 0):
        raise Unread("the latest block has no positive height: %r" % (h,))
    t = _field(block, ("block", "header", "time"), "the latest block")
    if not (isinstance(t, str) and re.match(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z\Z", t)):
        raise Unread("the latest block has no UTC time: %r" % (t,))
    cid = _field(block, ("block", "header", "chain_id"), "the latest block")
    if not (isinstance(cid, str) and cid):
        raise Unread("the latest block has no chain_id: %r" % (cid,))
    return int(h), t, cid


def reserve_address(get, height):
    """The address of the emission module account on the chain at `height`, or Unread."""
    d = get("/cosmos/auth/v1beta1/module_accounts/%s" % RESERVE_MODULE, height)
    if _field(d, ("account", "name"), "the reserve account") != RESERVE_MODULE:
        raise Unread("the reserve account is not the %s module account" % RESERVE_MODULE)
    addr = _field(d, ("account", "base_account", "address"), "the reserve account")
    if not isinstance(addr, str) or not _ADDRESS.match(addr):
        raise Unread("the reserve account has no valid address: %r" % (addr,))
    return addr


def read_supply(get, genesis_path):
    """The answer as a dict. Never raises: a term that could not be read is `"?"`, the figure with it, and `unread`
    names why. The terms that were read stay in the answer, each with the height they were read at."""
    unread, out = [], {"denom": DENOM, "chain_id": UNREAD, "height": UNREAD, "block_time": UNREAD, "total_supply_udndr": UNREAD,
                       "excluded": [], "excluded_total_udndr": UNREAD, "circulating_udndr": UNREAD,
                       "community_pool_udndr": UNREAD, "validator_pocket": UNREAD,
                       "method": "circulating = total supply - the balance of the emission module account (the reserve, "
                                 "the pools released and not yet paid, the fees of the judges) - the treasury, startup and team "
                                 "pockets of the published genesis, each whole (balance, delegated and unbonding, vested or not). "
                                 "The community pool and the validator pocket of the project are reported beside the figure "
                                 "and not subtracted. Every term is read at the height given."}

    def step(label, fn):
        try:
            return fn()
        except Unread as e:
            unread.append("%s: %s" % (label, e))
            return None

    block = step("height", lambda: get("/cosmos/base/tendermint/v1beta1/blocks/latest"))
    height = None
    if block is not None:
        got = step("height", lambda: block_header(block))
        if got:
            height, out["block_time"], chain_id = got
            out["height"] = height
            out["chain_id"] = chain_id
    if height is None:
        out["unread"] = unread
        return out

    total = step("total supply", lambda: amount(_field(get("/cosmos/bank/v1beta1/supply/by_denom?denom=%s" % DENOM, height),
                                                       ("amount", "amount"), "total supply"), "total supply"))
    if total is not None:
        if total <= 0:
            unread.append("total supply: it is zero, which no chain of this network holds")
            total = None
        else:
            out["total_supply_udndr"] = str(total)
    # The community pool is reported, not subtracted: its failure is a note beside the figure, not a reason for `?`.
    try:
        out["community_pool_udndr"] = _community_pool(get, height)
    except Unread as e:
        out["notes"] = ["community pool: %s" % e]

    parts = []     # (kind, address, balance, delegated, unbonding): all three read, or the account is unread
    reserve = step("emission account", lambda: reserve_address(get, height))

    def pockets_of_this_chain():
        gid = genesis_chain_id(genesis_path)
        if gid != chain_id:
            raise Unread("the published genesis is the chain %r, the node serves %r" % (gid, chain_id))
        return locked_accounts(genesis_path)

    locked = step("project pockets", pockets_of_this_chain)
    for kind, addr, whole in ([("emission_account", reserve, False)] if reserve else []) + [("project_pocket", a, True) for a in (locked or [])]:
        row = step("%s %s" % (kind, addr), lambda addr=addr, whole=whole: (
            _balance(get, addr, height),
            _delegated(get, addr, height) if whole else 0,
            _unbonding(get, addr, height) if whole else 0))
        if row is not None:
            parts.append((kind, addr) + row)
            out["excluded"].append({"kind": kind, "address": addr, "balance_udndr": str(row[0]),
                                    "delegated_udndr": str(row[1]), "unbonding_udndr": str(row[2]),
                                    "total_udndr": str(sum(row))})
    # The validator pocket of the project is reported, not subtracted (R258): like the community pool, a failure is a
    # note beside the figure. It is told from the locked accounts, so without them it is unread too.
    try:
        if locked is None:
            raise Unread("the project pockets are unread, so the validator pocket cannot be told from them")
        vaddr = validator_pocket_address(genesis_path, locked)
        vrow = (_balance(get, vaddr, height), _delegated(get, vaddr, height), _unbonding(get, vaddr, height))
        out["validator_pocket"] = {"address": vaddr, "balance_udndr": str(vrow[0]), "delegated_udndr": str(vrow[1]),
                                   "unbonding_udndr": str(vrow[2]), "total_udndr": str(sum(vrow))}
    except Unread as e:
        out.setdefault("notes", []).append("validator pocket: %s" % e)
    expected = (1 if reserve else 0) + len(locked or [])
    complete = reserve is not None and locked is not None and len(parts) == 1 + EXPECTED_LOCKED and len(parts) == expected
    if complete:
        excluded = sum(sum(p[2:]) for p in parts)
        out["excluded_total_udndr"] = str(excluded)
        if total is not None:
            if excluded > total:
                unread.append("the excluded accounts hold %d, more than the total supply %d: the terms disagree" % (excluded, total))
            else:
                out["circulating_udndr"] = str(total - excluded)
    if unread:
        out["unread"] = unread
    return out


class SupplyService:
    """The answer, read at most once per `ttl` seconds (a public route must not turn each request into ten reads of
    the node), and the same answer to every request inside the window. A failed read is kept for the window too."""

    def __init__(self, get, genesis_path, ttl=15.0, clock=time.monotonic):
        self._get, self._genesis, self._ttl, self._clock = get, genesis_path, ttl, clock
        self._lock = threading.Lock()
        self._at, self._doc = None, None

    def answer(self):
        """(HTTP status, JSON bytes): 200 with the figure, 503 when the figure is `?`."""
        with self._lock:
            now = self._clock()
            if self._doc is None or self._at is None or now - self._at >= self._ttl:
                self._doc = read_supply(self._get, self._genesis)
                self._at = now
            doc = self._doc
        body = json.dumps(doc, sort_keys=True, separators=(",", ":")).encode("utf-8")
        return (200 if doc["circulating_udndr"] != UNREAD else 503), body

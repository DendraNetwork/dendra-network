"""Bench of the circulating supply reader (G54): total supply minus the reserve and the locked accounts of the published
genesis, every term read at a single height and returned with the answer, `?` for any term that cannot be read.

What it holds, with the shipped functions and a fabricated chain (nothing of a real node is asked here; the same reader
runs against a disposable chain in dendra/onchain-staging/dendra_supply_disposable_test.sh):
  * the figure is total - reserve - the three locked accounts, each whole (balance, delegated, unbonding), and the
    answer carries every term, the height and the block time;
  * the rule of the zero: for every term, a read that fails, an answer without the field, a malformed amount (signed,
    exponent, decimal, empty, past the cap, a number where a string is written, another denom) makes the figure `?`,
    never a partial number and never a zero in place of the unread account; the terms that were read stay visible;
  * the list of locked accounts: no genesis, an unreadable one, not JSON, no accounts, two or four vesting accounts, a
    repeated one, an address that is not one: each is `?`;
  * terms that contradict each other (more excluded than the total) are `?`; a delegation list that does not fit one
    page is `?` (a sum over part of a list is a partial number);
  * the community pool is reported and not subtracted: unread, it is a note beside the figure, never a `?` of the figure;
  * the validator pocket of the project (R258) likewise: the one address of emission.params.project_addresses that is
    not a locked account, reported whole and not subtracted; a genesis that does not name it, or a term of it that
    cannot be read, is a note and a `?` of that field, never a `?` of the figure;
  * the service reads the node once per window whatever the requests, keeps a failed read for the window too, and says
    200 with a figure and 503 with `?`;
  * the HTTP reader: the height is asked in the header and the answer must confirm it (a different height, or none, is
    unread), a redirect is refused, an oversize answer, a 500, a non-JSON answer and a silent server are unread;
  * the route of the proof service: `GET /supply` serves the service's answer with its status, and the other routes are
    unchanged.
"""
import importlib
import json
import os
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.request import urlopen
from urllib.error import HTTPError

import pytest

MODEA_DIR = os.environ.get("DENDRA_MODEA_DIR") or os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if not os.path.isfile(os.path.join(MODEA_DIR, "circulating_supply.py")):
    raise FileNotFoundError(f"{MODEA_DIR}: circulating_supply.py is not there, so this bench has no subject")
sys.path.insert(0, MODEA_DIR)
cs = importlib.import_module("circulating_supply")

A = {n: "dendra1" + n * 38 for n in "qpzrv"}         # valid-shaped addresses: reserve, treasury, startup, team, validator
RESERVE, TREASURY, STARTUP, TEAM, VALIDATOR = A["q"], A["p"], A["z"], A["r"], A["v"]
LOCKED = [TREASURY, STARTUP, TEAM]
PROJECT = [VALIDATOR] + LOCKED                          # genesis_mainnet.go::projectPocketRoles
TOTAL = 10_000_000_000_000
HEIGHT = 4242
CHAIN_ID = "dendra-1"


def vesting(addr):
    return {"@type": cs.VESTING_TYPE, "base_vesting_account": {"base_account": {"address": addr}}}


def genesis_doc(addrs=None, project=None):
    accounts = [{"@type": "/cosmos.auth.v1beta1.BaseAccount", "address": "dendra1" + "m" * 38}]
    accounts += [vesting(a) for a in (LOCKED if addrs is None else addrs)]
    return {"chain_id": CHAIN_ID, "app_state": {"auth": {"accounts": accounts},
                                                "emission": {"params": {"project_addresses": PROJECT if project is None else project}}}}


@pytest.fixture()
def genesis(tmp_path):
    p = tmp_path / "genesis.json"
    p.write_text(json.dumps(genesis_doc()))
    return str(p)


class Chain:
    """A fabricated REST: `get(path, height)` of the reader, with a failure or a corruption per path prefix."""

    def __init__(self):
        self.total = TOTAL
        self.balance = {RESERVE: 3_000_000_000_000, TREASURY: 500_000_000_000, STARTUP: 800_000_000_000, TEAM: 400_000_000_000,
                        VALIDATOR: 100_000_000_000}
        self.delegated = {TREASURY: 1_500_000_000_000, STARTUP: 0, TEAM: 0, VALIDATOR: 600_000_000_000}
        self.unbonding = {TREASURY: 0, STARTUP: 200_000_000_000, TEAM: 0, VALIDATOR: 5}
        self.pool = "2800000000000.500000000000000000"
        self.calls = []
        self.fail = {}          # path fragment -> exception or a function (path, doc) -> doc
        self.next_key = None

    def expected(self):
        return TOTAL - (3_000_000_000_000 + (500 + 1500 + 800 + 200 + 400) * 10 ** 9)

    def get(self, path, height=None):
        self.calls.append((path, height))
        for frag, how in self.fail.items():
            if frag in path:
                if isinstance(how, Exception):
                    raise how
                return how(path, self._doc(path))
        return self._doc(path)

    def _doc(self, path):
        if path.startswith("/cosmos/base/tendermint/v1beta1/blocks/latest"):
            return {"block": {"header": {"chain_id": CHAIN_ID, "height": str(HEIGHT), "time": "2026-11-22T10:00:00.123456789Z"}}}
        if path.startswith("/cosmos/bank/v1beta1/supply/by_denom"):
            return {"amount": {"denom": "udndr", "amount": str(self.total)}}
        if path.startswith("/cosmos/auth/v1beta1/module_accounts/emission"):
            return {"account": {"@type": "/cosmos.auth.v1beta1.ModuleAccount", "name": "emission",
                                "base_account": {"address": RESERVE}}}
        if path.startswith("/cosmos/distribution/v1beta1/community_pool"):
            return {"pool": [{"denom": "udndr", "amount": self.pool}]}
        if path.startswith("/cosmos/bank/v1beta1/balances/"):
            addr = path.split("/")[5]
            return {"balance": {"denom": "udndr", "amount": str(self.balance[addr])}}
        if path.startswith("/cosmos/staking/v1beta1/delegations/"):
            addr = path.split("/")[5].split("?")[0]
            rows = [{"delegation": {}, "balance": {"denom": "udndr", "amount": str(self.delegated[addr])}}]
            return {"delegation_responses": rows, "pagination": {"next_key": self.next_key, "total": "1"}}
        if "/unbonding_delegations" in path:
            addr = path.split("/")[5]
            entries = [{"balance": str(self.unbonding[addr])}]
            return {"unbonding_responses": [{"entries": entries}], "pagination": {"next_key": None, "total": "1"}}
        raise AssertionError("an unexpected read: " + path)


def read(chain, genesis_path):
    return cs.read_supply(chain.get, genesis_path)


def test_the_figure_and_every_term(genesis):
    c = Chain()
    out = read(c, genesis)
    assert out["circulating_udndr"] == str(c.expected()) and c.expected() == 3_600_000_000_000
    assert out["total_supply_udndr"] == str(TOTAL) and out["height"] == HEIGHT and out["block_time"].endswith("Z")
    assert out["excluded_total_udndr"] == str(TOTAL - c.expected())
    assert [e["kind"] for e in out["excluded"]] == ["emission_account", "project_pocket", "project_pocket", "project_pocket"]
    assert [e["address"] for e in out["excluded"]] == [RESERVE] + LOCKED
    treasury = out["excluded"][1]
    assert (treasury["balance_udndr"], treasury["delegated_udndr"], treasury["unbonding_udndr"], treasury["total_udndr"]) == \
        ("500000000000", "1500000000000", "0", "2000000000000")
    assert out["community_pool_udndr"] == c.pool and "unread" not in out and "notes" not in out
    # every term but the first is asked at the height the answer gives
    assert all(h == HEIGHT for p, h in c.calls if "blocks/latest" not in p) and len(c.calls) > 8


def test_the_reserve_and_the_locked_accounts_are_subtracted_whole(genesis):
    c = Chain()
    base = int(read(c, genesis)["circulating_udndr"])
    c.delegated[STARTUP] = 7                                  # what a locked account has delegated leaves the figure
    assert int(read(c, genesis)["circulating_udndr"]) == base - 7
    c.unbonding[TEAM] = 11                                    # and what it has unbonding
    assert int(read(c, genesis)["circulating_udndr"]) == base - 18
    c.balance[RESERVE] += 5                                   # and the reserve
    assert int(read(c, genesis)["circulating_udndr"]) == base - 23


FAILURES = [
    ("the latest block", "blocks/latest", cs.Unread("down")),
    ("the total supply", "supply/by_denom", cs.Unread("down")),
    ("the reserve account", "module_accounts/emission", cs.Unread("down")),
    ("the reserve balance", "balances/" + RESERVE, cs.Unread("down")),
    ("a locked balance", "balances/" + STARTUP, cs.Unread("down")),
    ("a locked delegation list", "delegations/" + TREASURY, cs.Unread("down")),
    ("a locked unbonding list", "delegators/" + TEAM + "/unbonding", cs.Unread("down")),
]


@pytest.mark.parametrize("label,frag,exc", FAILURES, ids=[f[0] for f in FAILURES])
def test_an_unread_term_is_a_question_mark_never_a_partial_number(genesis, label, frag, exc):
    c = Chain()
    c.fail[frag] = exc
    out = read(c, genesis)
    assert out["circulating_udndr"] == "?"
    assert out["unread"] and any(label.split()[-1] in u or frag.split("/")[-1][:6] in u or "down" in u for u in out["unread"])
    if "blocks/latest" not in frag:
        assert out["height"] == HEIGHT                       # the height read is still the height of the other terms
    if "supply/by_denom" not in frag and "blocks/latest" not in frag:
        assert out["total_supply_udndr"] == str(TOTAL)       # the terms that were read stay visible


def test_the_unreadable_account_does_not_become_a_zero(genesis):
    c = Chain()
    c.fail["balances/" + TEAM] = cs.Unread("account unreadable")
    out = read(c, genesis)
    assert out["circulating_udndr"] == "?" and out["excluded_total_udndr"] == "?"
    assert TEAM not in [e["address"] for e in out["excluded"]] and len(out["excluded"]) == 3


BAD_AMOUNTS = ["-1", "+5", "1e5", "1.5", "", " 7", "0x10", "9" * 40, str(10 ** 30 + 1), None, 5, 5.0, True, ["5"], {"a": 1}]


@pytest.mark.parametrize("bad", BAD_AMOUNTS, ids=[repr(b)[:20] for b in BAD_AMOUNTS])
def test_a_malformed_amount_is_unread(genesis, bad):
    for where in ("supply/by_denom", "balances/" + TREASURY, "delegations/" + TREASURY, "delegators/" + STARTUP):
        c = Chain()

        def corrupt(path, doc, bad=bad):
            if "supply/by_denom" in path:
                doc["amount"]["amount"] = bad
            elif "/balances/" in path:
                doc["balance"]["amount"] = bad
            elif "/delegations/" in path:
                doc["delegation_responses"][0]["balance"]["amount"] = bad
            else:
                doc["unbonding_responses"][0]["entries"][0]["balance"] = bad
            return doc
        c.fail[where] = corrupt
        assert read(c, genesis)["circulating_udndr"] == "?", (where, bad)


MISSING = [("supply/by_denom", lambda d: d.pop("amount")), ("balances/" + RESERVE, lambda d: d.pop("balance")),
           ("delegations/" + TREASURY, lambda d: d.pop("delegation_responses")),
           ("delegations/" + TREASURY, lambda d: d.pop("pagination")),
           ("delegators/" + TEAM, lambda d: d.pop("unbonding_responses")),
           ("module_accounts/emission", lambda d: d.pop("account")),
           ("blocks/latest", lambda d: d["block"]["header"].pop("height")),
           ("blocks/latest", lambda d: d["block"]["header"].pop("chain_id")),
           ("blocks/latest", lambda d: d["block"]["header"].update(chain_id="")),
           ("delegations/" + TREASURY, lambda d: d.update(pagination="x")),
           ("delegations/" + TREASURY, lambda d: d.update(pagination=None)),
           ("delegations/" + TREASURY, lambda d: d.update(pagination=["next_key"])),
           ("delegators/" + TEAM, lambda d: d.update(pagination="x")),
           ("delegators/" + TEAM, lambda d: d.update(pagination=None)),
           ("delegators/" + TEAM, lambda d: d.update(pagination={"next_key": "AAEC"}))]


@pytest.mark.parametrize("frag,cut", MISSING, ids=[m[0] + str(i) for i, m in enumerate(MISSING)])
def test_a_missing_field_is_unread_never_the_zero_of_its_type(genesis, frag, cut):
    c = Chain()
    c.fail[frag] = lambda p, d: (cut(d), d)[1]
    assert read(c, genesis)["circulating_udndr"] == "?"


def test_another_denom_a_wrong_module_and_a_zero_supply_are_unread(genesis):
    c = Chain()
    c.fail["/balances/" + TEAM] = lambda p, d: {"balance": {"denom": "uatom", "amount": "5"}}
    assert read(c, genesis)["circulating_udndr"] == "?"
    c = Chain()
    c.fail["module_accounts/emission"] = lambda p, d: {"account": {"name": "jobs", "base_account": {"address": RESERVE}}}
    assert read(c, genesis)["circulating_udndr"] == "?"
    c = Chain()
    c.total = 0
    out = read(c, genesis)
    assert out["circulating_udndr"] == "?" and out["total_supply_udndr"] == "?"


def test_a_height_that_is_not_one_is_unread(genesis):
    for bad in ("0", "-3", "abc", "", None, 5):
        c = Chain()
        c.fail["blocks/latest"] = lambda p, d, bad=bad: {"block": {"header": {"chain_id": CHAIN_ID, "height": bad, "time": "2026-11-22T10:00:00Z"}}}
        out = read(c, genesis)
        assert out["circulating_udndr"] == "?" and out["height"] == "?", bad
    c = Chain()
    c.fail["blocks/latest"] = lambda p, d: {"block": {"header": {"chain_id": CHAIN_ID, "height": "5", "time": "yesterday"}}}
    assert read(c, genesis)["circulating_udndr"] == "?"


def test_more_excluded_than_the_total_is_unread(genesis):
    c = Chain()
    c.balance[RESERVE] = TOTAL + 1
    out = read(c, genesis)
    assert out["circulating_udndr"] == "?" and any("more than the total" in u for u in out["unread"])


def test_a_delegation_list_that_does_not_fit_one_page_is_unread(genesis):
    c = Chain()
    c.next_key = "AAEC"
    out = read(c, genesis)
    assert out["circulating_udndr"] == "?" and any("one page" in u for u in out["unread"])


def _write(tmp_path, text):
    p = tmp_path / "g.json"
    p.write_text(text)
    return str(p)


def test_the_list_of_locked_accounts(tmp_path):
    c = Chain()
    assert read(c, "")["circulating_udndr"] == "?"
    assert read(c, str(tmp_path / "missing.json"))["circulating_udndr"] == "?"
    for text in ("not json", "[]", "{}", json.dumps({"app_state": {"auth": {"accounts": "x"}}}),
                 json.dumps(genesis_doc([])), json.dumps(genesis_doc(LOCKED[:2])),
                 json.dumps(genesis_doc(LOCKED + [RESERVE])), json.dumps(genesis_doc([TREASURY, TREASURY, TEAM])),
                 json.dumps(genesis_doc(LOCKED[:2] + ["not-an-address"])),
                 json.dumps(genesis_doc(LOCKED[:2] + ["dendra1" + "A" * 38]))):
        out = read(Chain(), _write(tmp_path, text))
        assert out["circulating_udndr"] == "?" and out["unread"], text[:60]
    good = read(Chain(), _write(tmp_path, json.dumps(genesis_doc())))
    assert good["circulating_udndr"] != "?"


def test_the_community_pool_is_reported_and_not_subtracted(genesis):
    c = Chain()
    with_pool = read(c, genesis)
    c.pool = "1.000000000000000000"
    assert read(c, genesis)["circulating_udndr"] == with_pool["circulating_udndr"]
    c.fail["community_pool"] = cs.Unread("down")
    out = read(c, genesis)
    assert out["circulating_udndr"] == with_pool["circulating_udndr"]
    assert out["community_pool_udndr"] == "?" and out["notes"] and "unread" not in out
    c.fail["community_pool"] = lambda p, d: {"pool": [{"denom": "udndr", "amount": "5e3"}]}
    assert read(c, genesis)["community_pool_udndr"] == "?"
    c.fail["community_pool"] = lambda p, d: {"pool": []}
    assert read(c, genesis)["community_pool_udndr"] == "0"


VALIDATOR_WHOLE = {"address": VALIDATOR, "balance_udndr": "100000000000", "delegated_udndr": "600000000000",
                   "unbonding_udndr": "5", "total_udndr": "700000000005"}


def test_the_validator_pocket_is_reported_whole_and_not_subtracted(genesis):
    # R258: the validator pocket of the project is reported beside the figure, as the community pool is, and not
    # subtracted; it is the one project address of the genesis that is not a locked account.
    c = Chain()
    out = read(c, genesis)
    assert out["validator_pocket"] == VALIDATOR_WHOLE
    assert out["circulating_udndr"] == str(c.expected()) and "notes" not in out and "unread" not in out
    assert VALIDATOR not in [e["address"] for e in out["excluded"]]
    assert all(h == HEIGHT for p, h in c.calls if VALIDATOR in p) and sum(VALIDATOR in p for p, _ in c.calls) == 3
    c.balance[VALIDATOR] += 7
    c.delegated[VALIDATOR] += 11
    c.unbonding[VALIDATOR] += 13                               # what it holds, bonds or unbonds is not subtracted
    again = read(c, genesis)
    assert again["circulating_udndr"] == out["circulating_udndr"] and again["validator_pocket"]["total_udndr"] == "700000000036"
    assert "validator pocket" in again["method"]


@pytest.mark.parametrize("frag", ["balances/" + VALIDATOR, "delegations/" + VALIDATOR, "delegators/" + VALIDATOR])
def test_an_unread_validator_pocket_is_a_note_never_a_question_mark_of_the_figure(genesis, frag):
    c = Chain()
    figure = read(c, genesis)["circulating_udndr"]
    c.fail[frag] = cs.Unread("down")
    out = read(c, genesis)
    assert out["validator_pocket"] == "?" and any(n.startswith("validator pocket:") for n in out["notes"])
    assert out["circulating_udndr"] == figure and "unread" not in out
    c.fail[frag] = lambda p, d: (d.update(balance={"denom": "udndr", "amount": "-1"}) if "/balances/" in p else d.clear(), d)[1]
    assert read(c, genesis)["validator_pocket"] == "?"           # a malformed or missing field is unread too


def test_the_validator_pocket_is_told_only_from_a_genesis_that_names_it(tmp_path):
    other = "dendra1" + "x" * 38
    for project in (None, "x", [], LOCKED, PROJECT + [other], [VALIDATOR, VALIDATOR] + LOCKED[:2],
                    [other] + LOCKED[:2] + [VALIDATOR], ["not-an-address"] + LOCKED, [5] + LOCKED):
        doc = genesis_doc(project=project)
        if project is None:
            doc["app_state"].pop("emission")
        out = read(Chain(), _write(tmp_path, json.dumps(doc)))
        assert out["validator_pocket"] == "?" and any(n.startswith("validator pocket:") for n in out["notes"]), project
        assert out["circulating_udndr"] != "?" and "unread" not in out, project
    # the order of the list does not matter, only that the four are the validator and the three locked accounts
    out = read(Chain(), _write(tmp_path, json.dumps(genesis_doc(project=LOCKED + [VALIDATOR]))))
    assert out["validator_pocket"] == VALIDATOR_WHOLE and "notes" not in out
    # no locked accounts read, no validator pocket told from them: both say why
    out = read(Chain(), _write(tmp_path, json.dumps(genesis_doc(LOCKED[:2]))))
    assert out["circulating_udndr"] == "?" and out["validator_pocket"] == "?" and out["notes"]


def test_the_service_reads_once_per_window_and_says_503_for_a_question_mark(genesis):
    now = [100.0]
    c = Chain()
    svc = cs.SupplyService(c.get, genesis, ttl=15, clock=lambda: now[0])
    code, body = svc.answer()
    n = len(c.calls)
    assert code == 200 and json.loads(body)["circulating_udndr"] == str(c.expected())
    for _ in range(5):
        assert svc.answer() == (code, body)
    assert len(c.calls) == n                                   # five requests, no read
    now[0] += 15
    c.balance[RESERVE] += 1
    code2, body2 = svc.answer()
    assert len(c.calls) > n and json.loads(body2)["circulating_udndr"] == str(c.expected() - 1)
    now[0] += 15
    c.fail["supply/by_denom"] = cs.Unread("down")
    code3, body3 = svc.answer()
    assert code3 == 503 and json.loads(body3)["circulating_udndr"] == "?"
    m = len(c.calls)
    assert svc.answer() == (503, body3) and len(c.calls) == m   # a failed read is kept for the window too


# ---- the HTTP reader, against a local server ------------------------------------------------------------------------
class _Server:
    def __init__(self, behave):
        outer = self

        class H(BaseHTTPRequestHandler):
            def do_GET(self):
                outer.requests.append((self.path, dict(self.headers)))
                behave(self)

            def log_message(self, *a):
                pass
        self.requests = []
        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.base = "http://127.0.0.1:%d" % self.srv.server_address[1]
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()

    def close(self):
        self.srv.shutdown()
        self.srv.server_close()


def _reply(h, code=200, body=b'{"ok": true}', headers=()):
    h.send_response(code)
    for k, v in headers:
        h.send_header(k, v)
    h.send_header("Content-Length", str(len(body)))
    h.end_headers()
    h.wfile.write(body)


def _serve(behave):
    s = _Server(behave)
    return s


def test_the_http_reader_asks_the_height_and_needs_it_confirmed():
    s = _serve(lambda h: _reply(h, headers=[("Grpc-Metadata-X-Cosmos-Block-Height", "77")]))
    try:
        get = cs.make_get(s.base, timeout=3)
        assert get("/x", 77) == {"ok": True}
        assert {k.lower(): v for k, v in s.requests[-1][1].items()}.get("x-cosmos-block-height") == "77"
        with pytest.raises(cs.Unread, match="answered at"):
            get("/x", 78)                                      # the node answered at another height
        assert get("/x") == {"ok": True}                        # no height asked, none needed
    finally:
        s.close()
    s = _serve(lambda h: _reply(h))                             # a node that does not say at which height it read
    try:
        with pytest.raises(cs.Unread, match="answered at"):
            cs.make_get(s.base, timeout=3)("/x", 77)
    finally:
        s.close()


def test_the_http_reader_refuses_what_it_cannot_trust():
    cases = {
        "a redirect": lambda h: _reply(h, 302, b"", [("Location", "http://127.0.0.1:1/")]),
        "an error status": lambda h: _reply(h, 500, b'{"message": "boom"}'),
        "a 404": lambda h: _reply(h, 404, b'{"message": "not found"}'),
        "not JSON": lambda h: _reply(h, 200, b"<html>"),
        "a JSON list": lambda h: _reply(h, 200, b"[1]"),
        "an oversize answer": lambda h: _reply(h, 200, b"{" + b" " * (5 * 1024 * 1024) + b"}"),
    }
    for behave in cases.values():
        s = _serve(behave)
        try:
            with pytest.raises(cs.Unread):
                cs.make_get(s.base, timeout=3)("/x")
        except pytest.fail.Exception:
            raise
        finally:
            s.close()
    with pytest.raises(cs.Unread):
        cs.make_get("http://127.0.0.1:1", timeout=1)("/x")     # nothing listens
    with pytest.raises(cs.Unread, match="no REST address"):
        cs.make_get(None)("/x")


# The node's block store holds the latest height a moment before the application has committed it: a read pinned there
# answers HTTP 500 with this message, then succeeds.
NOT_COMMITTED_BODY = (b'{"code":2,"message":"codespace sdk code 26: invalid height: cannot query with height in the future; '
                      b'please provide a valid height","details":[]}')
PINNED = [("Grpc-Metadata-X-Cosmos-Block-Height", "77")]


def test_the_http_reader_waits_for_a_height_the_node_is_still_committing():
    seen = []

    def behave(h):
        seen.append(1)
        if len(seen) < 3:
            _reply(h, 500, NOT_COMMITTED_BODY)
        else:
            _reply(h, headers=PINNED)

    s = _serve(behave)
    try:
        assert cs.make_get(s.base, timeout=3)("/x", 77) == {"ok": True}
        assert len(s.requests) == 3
    finally:
        s.close()


def test_the_wait_for_a_height_is_bounded(monkeypatch):
    monkeypatch.setattr(cs, "NOT_COMMITTED_WAIT_S", 0.4)
    t0 = time.monotonic()

    def behave(h):                      # the height arrives long after the bound: a reader that still asks would see it
        if time.monotonic() - t0 < 3:
            _reply(h, 500, NOT_COMMITTED_BODY)
        else:
            _reply(h, headers=PINNED)

    s = _serve(behave)
    try:
        with pytest.raises(cs.Unread, match="500"):
            cs.make_get(s.base, timeout=3)("/x", 77)
        assert 1 < len(s.requests) < 10 and time.monotonic() - t0 < 2.5
    finally:
        s.close()


@pytest.mark.parametrize("label,code,body,height", [
    ("another server error", 500, b'{"message": "boom"}', 77),
    ("the same words under another status", 400, NOT_COMMITTED_BODY, 77),
    ("no height asked", 500, NOT_COMMITTED_BODY, None),
])
def test_only_a_height_not_committed_yet_is_asked_again(label, code, body, height):
    s = _serve(lambda h: _reply(h, code, body))
    try:
        with pytest.raises(cs.Unread):
            cs.make_get(s.base, timeout=3)("/x", height)
        assert len(s.requests) == 1, label
    finally:
        s.close()


def test_the_http_reader_gives_up_on_a_silent_server():
    release = threading.Event()
    s = _serve(lambda h: release.wait(5))
    try:
        t0 = time.monotonic()
        with pytest.raises(cs.Unread):
            cs.make_get(s.base, timeout=0.5)("/x")
        assert time.monotonic() - t0 < 4
    finally:
        release.set()
        s.close()


# ---- the route of the proof service --------------------------------------------------------------------------------
def test_the_route_serves_the_answer_with_its_status(genesis, monkeypatch):
    tp = importlib.import_module("the_proof")
    c = Chain()
    svc = cs.SupplyService(c.get, genesis, ttl=60)
    monkeypatch.setattr(tp, "supply_service", lambda: svc)
    srv = ThreadingHTTPServer(("127.0.0.1", 0), tp.Handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    base = "http://127.0.0.1:%d" % srv.server_address[1]
    try:
        with urlopen(base + "/supply") as r:
            assert r.status == 200 and r.headers["Content-Type"] == "application/json"
            doc = json.loads(r.read())
        assert doc["circulating_udndr"] == str(c.expected()) and doc["height"] == HEIGHT
        with urlopen(base + "/supply?x=1") as r:
            assert r.status == 200
        with urlopen(base + "/health") as r:
            assert json.loads(r.read()) == {"status": "ok"}
        with pytest.raises(HTTPError) as e:
            urlopen(base + "/supply/other")
        assert e.value.code == 404
        c.fail["supply/by_denom"] = cs.Unread("down")
        svc2 = cs.SupplyService(c.get, genesis, ttl=60)
        monkeypatch.setattr(tp, "supply_service", lambda: svc2)
        with pytest.raises(HTTPError) as e:
            urlopen(base + "/supply")
        assert e.value.code == 503 and json.loads(e.value.read())["circulating_udndr"] == "?"
    finally:
        srv.shutdown()
        srv.server_close()


def test_a_genesis_of_another_chain_is_not_the_one_of_this_node(tmp_path):
    out = read(Chain(), _write(tmp_path, json.dumps(dict(genesis_doc(), chain_id="dendra-2"))))
    assert out["circulating_udndr"] == "?" and any("dendra-2" in u for u in out["unread"])
    assert out["chain_id"] == CHAIN_ID and out["total_supply_udndr"] == str(TOTAL)
    for doc in (genesis_doc(), ):
        doc.pop("chain_id")
        assert read(Chain(), _write(tmp_path, json.dumps(doc)))["circulating_udndr"] == "?"
    assert read(Chain(), _write(tmp_path, json.dumps(dict(genesis_doc(), chain_id=7))))["circulating_udndr"] == "?"
    assert read(Chain(), _write(tmp_path, json.dumps(dict(genesis_doc(), chain_id=""))))["circulating_udndr"] == "?"
    assert read(Chain(), _write(tmp_path, json.dumps(genesis_doc())))["circulating_udndr"] != "?"


def test_a_page_that_is_not_an_object_never_raises(genesis):
    for bad in ("x", 5, ["a"], True):
        for frag, key in (("delegations/" + TREASURY, "pagination"), ("delegators/" + TEAM, "pagination")):
            c = Chain()
            c.fail[frag] = lambda p, d, bad=bad, key=key: dict(d, **{key: bad})
            out = read(c, genesis)
            assert out["circulating_udndr"] == "?" and out["unread"], (frag, bad)

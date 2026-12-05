# -*- coding: utf-8 -*-
"""One machine, one row -- and the chain's own counts beside the declared inventory.

Each machine whose miner is registered posts two reports: the unsigned one deploy/join.sh posts before the miner
exists on chain (namespace `decl::`), and the signed one publish-capacity.sh posts afterwards (`signed::`). Summed
as two rows, they would count the machine twice in `live_nodes`, `machines` and every total: an over-count, the
direction this registry refuses everywhere else.

What these cases hold, against the shipped `aggregate`, `declared_folded_keys`, `onchain_block` and HTTP handler:
  * a declared report is folded into the signed report of the same identity on the same machine (same `machine`
    and same `node_id`, or same `machine` and one of its `miner_ids` proven by a signed report): one row, totals
    counted once, the top-level block included;
  * a declared report with no signed twin stays listed and counted; two machines are never merged -- not even
    when a signed report copies the `node_id` every row publishes, nor when one signed report bears a name many
    machines share -- and two cards of one machine (same `machine`, two `node_id`) are two identities, never
    merged either; an empty `machine` folds nothing;
  * `verified` is unchanged by the folding;
  * the `onchain` block is read from the chain through the shipped reader and a real `dendrad` invocation (a fake
    executable on PATH, a fake RPC on a local port). A count includes registration grace and proof epochs
    from the keeper at that block. Missing state, a wrong height or key, and incomplete reads are exercised;
  * one reading serves every GET for ONCHAIN_CACHE_S, then expires;
  * /metrics emits the chain's counts only when they were read.
The subject can be pointed at a mutated copy (DENDRA_CAPACITY_SERVER_FILE), so a harness can show each case
turns red.
"""
import base64
import importlib.util
import json
import os
import socket
import stat
import sys
import threading
import time
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest

MODEA = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(MODEA))

if os.environ.get("DENDRA_CAPACITY_SERVER_FILE"):
    _spec = importlib.util.spec_from_file_location("capacity_server", os.environ["DENDRA_CAPACITY_SERVER_FILE"])
    cs = importlib.util.module_from_spec(_spec)
    sys.modules["capacity_server"] = cs
    _spec.loader.exec_module(cs)
else:
    import capacity_server as cs  # noqa: E402

NL = chr(10)
# Synthetic identities, in the shapes the chain and the probe serve (`dm1` + 22, `m-` + 10). Never real ones:
# pairing a real node name with a real miner id in a published file would state a link nobody measured.
IDS = ["dm1benchminera0000000000a", "dm1benchminerb0000000000b", "dm1benchminerc0000000000c",
       "dm1benchminerd0000000000d", "dm1benchminere0000000000e", "dm1benchminerf0000000000f",
       "dm1benchminerg0000000000g", "dm1benchminerh0000000000h"]
NOT_READ = {"measured": False, "why": "the chain is not read in this case"}
TOTALS = ("live_nodes", "known_nodes", "machines", "gpu_nodes", "gpus", "vram_total_mb", "ram_total_mb",
          "cpu_cores_total", "judge_capable", "judges_declared", "judge_roles", "distinct_models", "models", "tiers")


def _posted(node_id, miner_ids, proven="", machine="5f2c0e7a91d3", vram=16384, ram=32768, cores=32, tier=4,
            model="qwen3:14b", role="active", share=None, ts=None):
    """A report as POSTed and cleaned by the shipped `_clean`; `proven` is what do_POST sets after the signature."""
    body = {"node_id": node_id, "machine": machine, "backend": "gpu", "gpu": "NVIDIA GeForce RTX 5060 Ti",
            "gpu_count": 1, "vram_mb": vram, "ram_mb": ram, "cpu_cores": cores, "tier": tier, "model": model,
            "can_judge": True, "judge_backend": "cpu", "judge_role": role, "miner_ids": list(miner_ids)}
    if share is not None:
        body["host_share"] = share
    rep = cs._clean(json.loads(json.dumps(body)))
    rep["_proven"] = proven
    if ts is not None:
        rep["ts"] = ts
    return rep


def _store(*reps):
    return {cs.storage_key(r): r for r in reps}


def _agg(monkeypatch, *reps):
    monkeypatch.setattr(cs, "_onchain_miner_ids", lambda: set(IDS))
    return cs.aggregate(_store(*reps), NOT_READ)


def _rows(a, node_id):
    return [r for r in a["nodes"] if r["node_id"] == node_id]


# -- 1. one machine, one row -----------------------------------------------------------------------------
def test_a_signed_machine_and_its_declared_twin_make_one_row_and_one_count(monkeypatch):
    # The shape measured on the registry: join.sh's report names the kit's `m-` name, the signed one proves `dm1`.
    signed = _posted("m-a1a1a1a1a1", [IDS[0]], proven=IDS[0])
    declared = _posted("m-a1a1a1a1a1", ["m-a1a1a1a1a1"])
    both = _agg(monkeypatch, signed, declared)
    alone = _agg(monkeypatch, signed)
    rows = _rows(both, "m-a1a1a1a1a1")
    assert len(rows) == 1 and len(both["nodes"]) == 1, both["nodes"]
    assert rows[0]["registered_onchain"] is True, "the row kept is the signed one"
    for k in TOTALS:
        assert both[k] == alone[k], (k, both[k], alone[k])
    # ...and the totals are the ones of one machine, so the case cannot pass merely because both are wrong alike.
    assert (both["live_nodes"], both["machines"], both["gpu_nodes"], both["judge_capable"],
            both["judges_declared"]) == (1, None, 1, 1, 1)
    assert both["vram_total_mb"] == cs._round_mb(16384) and both["ram_total_mb"] == cs._round_mb(32768)
    assert both["models"] == {"qwen3:14b": 1} and both["tiers"] == {"4": 1}
    assert both["verified"] == alone["verified"], "the verified block does not move"
    assert both["declared_folded"] == 1 and alone["declared_folded"] == 0


def test_the_registry_measured_on_2026_10_08_reads_four_machines(monkeypatch):
    reps = []
    for i, nid in enumerate(("m-a1a1a1a1a1", "m-b2b2b2b2b2", "m-c3c3c3c3c3")):
        reps += [_posted(nid, [IDS[i]], proven=IDS[i], machine="box%d" % i), _posted(nid, [nid], machine="box%d" % i)]
    reps.append(_posted("m-d4d4d4d4d4", ["m-d4d4d4d4d4"], machine="box3", vram=12288, tier=3, model="mistral-nemo"))
    a = _agg(monkeypatch, *reps)
    assert len(reps) == 7
    assert (len(a["nodes"]), a["known_nodes"], a["live_nodes"], a["machines"], a["gpu_nodes"]) == (4, 4, 4, None, 4)
    assert a["declared_folded"] == 3
    assert sum(1 for r in a["nodes"] if r["registered_onchain"]) == 3
    assert a["verified"]["live_nodes"] == 3 and a["verified"]["machines"] is None
    assert a["vram_total_mb"] == 3 * cs._round_mb(16384) + cs._round_mb(12288)


def test_a_declared_report_naming_a_signed_miner_id_is_folded(monkeypatch):
    a = _agg(monkeypatch, _posted("m-signed", [IDS[0]], proven=IDS[0]), _posted("m-other-name", [IDS[0]]))
    assert [r["node_id"] for r in a["nodes"]] == ["m-signed"]
    assert a["live_nodes"] == 1 and a["declared_folded"] == 1


def test_a_declared_report_without_a_signed_twin_stays_listed_and_counted(monkeypatch):
    a = _agg(monkeypatch, _posted("m-old-kit", ["m-old-kit"]))
    assert len(a["nodes"]) == 1 and a["nodes"][0]["registered_onchain"] is False
    assert a["live_nodes"] == 1 and a["vram_total_mb"] == cs._round_mb(16384) and a["declared_folded"] == 0


def test_two_machines_are_never_merged(monkeypatch):
    s = _posted("m-alpha", [IDS[0]], proven=IDS[0], machine="aaaaaaaaaaaa")
    d = _posted("m-beta", ["m-beta"], machine="bbbbbbbbbbbb", vram=12288)
    a = _agg(monkeypatch, s, d)
    assert sorted(r["node_id"] for r in a["nodes"]) == ["m-alpha", "m-beta"]
    assert a["live_nodes"] == 2 and a["machines"] is None and a["declared_folded"] == 0
    assert a["vram_total_mb"] == cs._round_mb(16384) + cs._round_mb(12288)


def test_two_cards_of_one_machine_are_two_identities_never_merged(monkeypatch):
    # deploy/join.sh --gpus: every card is its own identity, all with the same `machine`. The second card's
    # signature has not landed yet: its declared report must stay, not vanish behind its neighbour's.
    s = _posted("m-rig", [IDS[0]], proven=IDS[0], machine="rigrigrigrig")
    d = _posted("m-rig-g1", ["m-rig-g1"], machine="rigrigrigrig", share="secondary", vram=8192)
    a = _agg(monkeypatch, s, d)
    assert sorted(r["node_id"] for r in a["nodes"]) == ["m-rig", "m-rig-g1"], a["nodes"]
    assert a["gpu_nodes"] == 2 and a["declared_folded"] == 0
    assert a["vram_total_mb"] == cs._round_mb(16384) + cs._round_mb(8192)


def test_a_signed_report_copying_a_published_node_id_folds_no_other_machine(monkeypatch):
    # A registered miner signs a report with the `node_id` of a victim, which every
    # row publishes. The victim's machine key is never published, so the signer cannot copy it.
    victim = _posted("m-victim", ["m-victim"], machine="0a0a0a0a0a0a", vram=12288)
    forged = _posted("m-victim", [IDS[0]], proven=IDS[0], machine="fefefefefefe")
    a = _agg(monkeypatch, victim, forged)
    assert len(a["nodes"]) == 2 and a["declared_folded"] == 0, a["nodes"]
    assert a["live_nodes"] == 2 and a["vram_total_mb"] == cs._round_mb(16384) + cs._round_mb(12288)
    assert sorted(r["registered_onchain"] for r in a["nodes"]) == [False, True]


def test_one_signed_report_never_folds_several_machines_sharing_a_name(monkeypatch):
    # `node` is deploy/join.sh's fallback when it has no miner id, and two operators
    # may pick the same --id. Only the twin on the same machine is folded.
    signed = _posted("node", [IDS[0]], proven=IDS[0], machine="aaaaaaaaaaaa")
    twin = _posted("node", ["node"], machine="aaaaaaaaaaaa")
    others = [_posted("node", ["node"], machine=m) for m in ("bbbbbbbbbbbb", "cccccccccccc", "dddddddddddd")]
    a = _agg(monkeypatch, signed, twin, *others)
    assert len(a["nodes"]) == 4 and a["live_nodes"] == 4 and a["declared_folded"] == 1, a["nodes"]
    assert cs.declared_folded_keys(_store(signed, twin, *others)) == {cs.storage_key(twin)}


def test_a_declared_report_naming_a_signed_miner_id_on_another_machine_is_not_folded(monkeypatch):
    s = _posted("m-signed", [IDS[0]], proven=IDS[0], machine="aaaaaaaaaaaa")
    d = _posted("m-elsewhere", [IDS[0]], machine="bbbbbbbbbbbb")
    a = _agg(monkeypatch, s, d)
    assert sorted(r["node_id"] for r in a["nodes"]) == ["m-elsewhere", "m-signed"]
    assert a["live_nodes"] == 2 and a["declared_folded"] == 0


def test_an_empty_machine_folds_nothing(monkeypatch):
    # An empty `machine` names no machine: equal emptiness is not the same host.
    s = _posted("m-blank", [IDS[0]], proven=IDS[0], machine="")
    d = _posted("m-blank", ["m-blank"], machine="")
    a = _agg(monkeypatch, s, d)
    assert len(a["nodes"]) == 2 and a["declared_folded"] == 0, a["nodes"]


def test_a_stale_signed_report_keeps_its_row_against_a_fresh_declared_twin(monkeypatch):
    # An unsigned deposit, which anyone can make, must not change how a signed identity reads.
    old = int(time.time()) - cs.STALE_S - 60
    a = _agg(monkeypatch, _posted("m-x", [IDS[0]], proven=IDS[0], ts=old), _posted("m-x", ["m-x"]))
    assert len(a["nodes"]) == 1
    assert a["nodes"][0]["registered_onchain"] is True and a["nodes"][0]["stale"] is True
    assert a["live_nodes"] == 0 and a["declared_folded"] == 1


def test_a_signed_report_is_never_folded(monkeypatch):
    s0 = _posted("m-shared-name", [IDS[0]], proven=IDS[0])
    s1 = _posted("m-shared-name", [IDS[1]], proven=IDS[1])
    forged = _posted("m-shared-name", [IDS[0], IDS[1]])
    a = _agg(monkeypatch, s0, s1, forged)
    assert len(a["nodes"]) == 2 and all(r["registered_onchain"] for r in a["nodes"])
    assert a["verified"]["live_nodes"] == 2 and a["declared_folded"] == 1
    assert set(cs.declared_folded_keys(_store(s0, s1, forged))) == {cs.storage_key(forged)}


def test_the_provenance_says_how_the_folding_is_done(monkeypatch):
    t = _agg(monkeypatch)["_provenance"]["folding"]
    for must in ("`node_id`", "same machine", "no row carries", "folds nothing", "never by machine alone",
                 "signed report is the one kept", "stays listed", "`verified`", "`declared_folded`"):
        assert must in t, must


# -- 2. the same, over HTTP, as a joiner reaches it ------------------------------------------------------
def _serve(monkeypatch, tmp_path):
    monkeypatch.setattr(cs, "DB", tmp_path / "capacity.json")
    monkeypatch.setattr(cs, "_RATE", {})
    srv = ThreadingHTTPServer(("127.0.0.1", 0), cs.Handler)
    threading.Thread(target=srv.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True).start()
    return srv, "http://127.0.0.1:%d" % srv.server_address[1]


def _get(url):
    with urllib.request.urlopen(url, timeout=20) as r:
        return r.read().decode()


def test_over_http_the_declared_twin_is_folded_and_metrics_follow(monkeypatch, tmp_path):
    monkeypatch.setattr(cs, "_onchain_miner_ids", lambda: set(IDS))
    monkeypatch.setattr(cs, "onchain_block", lambda: dict(NOT_READ))
    monkeypatch.setattr(cs, "_proven_miner_of", lambda h, b: (h.get("X-Bench-Proof") or "").strip())
    srv, base = _serve(monkeypatch, tmp_path)
    try:
        def post(body, proof=""):
            # A proven report carries the signed height and sequence (capacity_server._signed_order).
            signed = {"X-Dendra-Height": "0", "X-Dendra-Seq": "1"} if proof else {}
            req = urllib.request.Request(base + "/capacity", data=json.dumps(body).encode(), method="POST",
                                         headers={"Content-Type": "application/json", "X-Bench-Proof": proof,
                                                  **signed})
            with urllib.request.urlopen(req, timeout=10) as r:
                assert r.status == 200
        common = {"node_id": "m-joiner", "machine": "abcabcabcabc", "backend": "gpu", "gpu": "RTX 5060 Ti",
                  "gpu_count": 1, "vram_mb": 16384, "ram_mb": 32768, "cpu_cores": 32, "tier": 4,
                  "model": "qwen3:14b", "can_judge": True}
        post(dict(common, miner_ids=["m-joiner"]))                       # join.sh, before the registration
        post(dict(common, miner_ids=[IDS[2]]), proof=IDS[2])             # publish-capacity.sh, signed
        a = json.loads(_get(base + "/capacity"))
        metrics = _get(base + "/metrics").splitlines()
    finally:
        srv.shutdown()
        srv.server_close()
    assert [r["node_id"] for r in a["nodes"]] == ["m-joiner"] and a["nodes"][0]["registered_onchain"] is True
    assert a["live_nodes"] == 1 and a["declared_folded"] == 1 and a["verified"]["live_nodes"] == 1
    assert "dendra_capacity_live_nodes 1" in metrics
    assert "dendra_capacity_declared_folded 1" in metrics
    assert "dendra_capacity_onchain_measured 0" in metrics
    assert not any(m.startswith("dendra_capacity_onchain_present_miners") for m in metrics), (
        "a count that was not read must not be emitted: an absent series is unknown, a 0 is a measurement")


# -- 3. the chain's counts: the shipped reader, a real `dendrad` invocation ---------------------------------
HEIGHT, EB = 32720, 288
FIRST = (HEIGHT // EB - 1) * EB          # 32256: the start of the previous window, computed the chain's way

_FAKE_DENDRAD = """
import json, os, sys, time
scenario = json.load(open(os.environ["CAPACITY_FAKE_CHAIN"]))
args = sys.argv[1:]
with open(scenario["log"], "a") as f:
    print(" ".join(args), file=f)
def fail(msg):
    print(msg, file=sys.stderr)
    sys.exit(1)
if args[:3] == ["query", "jobs", "list-miner"]:
    if scenario.get("miners") is None:
        fail("post failed: connection refused")
    page = args[args.index("--page-key") + 1] if "--page-key" in args else ""
    if scenario.get("split_registry") and not page:
        miners, next_key = scenario["miners"][:1], "second"
    else:
        miners = scenario["miners"][1:] if page == "second" else scenario["miners"]
        next_key = None
    print(json.dumps({"miner": miners, "pagination": {"next_key": next_key}}))
elif args[:3] == ["query", "jobs", "params"]:
    if scenario.get("params") is None:
        fail("post failed: connection refused")
    print(json.dumps({"params": scenario["params"]}))
else:
    fail("unknown command: " + " ".join(args))
"""


class _Rpc(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_GET(self):
        path = urllib.parse.urlsplit(self.path)
        scenario = self.server.scenario
        if path.path == "/status":
            result = {"sync_info": scenario["status"]}
        elif path.path == "/abci_query":
            query = urllib.parse.parse_qs(path.query)
            assert query["path"] == ['"/store/jobs/key"']
            key = bytes.fromhex(query["data"][0].removeprefix("0x"))
            table, mid = key.decode().split("/value/")
            field = {"miner_registered_height": "registered", "miner_last_present_epoch": "epochs"}[table]
            value = scenario[field].get(mid)
            height = scenario["status"]["latest_block_height"]
            assert query["height"] == [height]
            response = {"code": 0, "height": height, "key": base64.b64encode(key).decode(),
                        "value": None if value is None else base64.b64encode(value.to_bytes(8, "big")).decode()}
            response.update(scenario.get("bad_response", {}))
            result = {"response": response}
        else:
            self.send_error(404)
            return
        body = json.dumps({"jsonrpc": "2.0", "id": -1, "result": result}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


class FakeChain:
    def __init__(self, tmp_path, monkeypatch, rpc=True):
        self.dir = tmp_path / "chain"
        (self.dir / "bin").mkdir(parents=True)
        exe = self.dir / "bin" / "dendrad"
        exe.write_text("#!" + sys.executable + NL + _FAKE_DENDRAD.lstrip(), encoding="utf-8")
        exe.chmod(exe.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)
        self.log = self.dir / "calls.log"
        self.log.write_text("", encoding="utf-8")
        self.scenario_path = self.dir / "scenario.json"
        self.srv = None
        if rpc:
            self.srv = ThreadingHTTPServer(("127.0.0.1", 0), _Rpc)
            threading.Thread(target=self.srv.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True).start()
            port = self.srv.server_address[1]
        else:
            s = socket.socket()
            s.bind(("127.0.0.1", 0))
            port = s.getsockname()[1]
            s.close()                                      # nothing listens there: a mute node
        self.node = "tcp://127.0.0.1:%d" % port
        monkeypatch.setenv("DENDRA_NODE", self.node)
        monkeypatch.setenv("CAPACITY_FAKE_CHAIN", str(self.scenario_path))
        monkeypatch.setenv("PATH", str(self.dir / "bin") + os.pathsep + os.environ.get("PATH", ""))
        monkeypatch.setitem(cs._MINERS, "t", 0.0)
        monkeypatch.setitem(cs._MINERS, "ids", set())
        monkeypatch.setitem(cs._MINERS, "ops", {})
        monkeypatch.setattr(cs, "_ONCHAIN", (0.0, None))
        self.set()

    def set(self, **kw):
        sc = {"log": str(self.log),
              "miners": [{"miner_id": m, "operator": "dendra1op" + m[-6:]} for m in IDS],
              "params": {"min_stake": "1000000", "avail_epoch_blocks": str(EB)},
              "registered": {mid: FIRST - 1 for mid in IDS},
              "epochs": {mid: HEIGHT // EB - 1 for mid in IDS[:4]},
              "status": {"latest_block_height": str(HEIGHT), "earliest_block_height": "1", "catching_up": False}}
        sc.update(kw)
        self.scenario_path.write_text(json.dumps(sc), encoding="utf-8")
        if self.srv is not None:
            self.srv.scenario = sc

    def calls(self, prefix):
        return [c for c in self.log.read_text(encoding="utf-8").splitlines() if c.startswith(prefix)]

    def close(self):
        if self.srv is not None:
            self.srv.shutdown()
            self.srv.server_close()


posix_only = pytest.mark.skipif(os.name == "nt", reason="the fake dendrad is an executable script (POSIX)")


@pytest.fixture
def chain(tmp_path, monkeypatch):
    c = FakeChain(tmp_path, monkeypatch)
    yield c
    c.close()


@pytest.fixture
def mute_chain(tmp_path, monkeypatch):
    c = FakeChain(tmp_path, monkeypatch, rpc=False)
    yield c
    c.close()


def _unmeasured(block):
    """`measured: false`, a reason, and not one count -- never a zero standing for a failure."""
    return (block.get("measured") is False and isinstance(block.get("why"), str) and block["why"]
            and set(block) == {"measured", "why"})


@posix_only
def test_onchain_counts_the_registered_and_the_present_miners(chain):
    b = cs.onchain_block().public
    assert b == {"measured": True, "registered": 8, "present": 4, "window_start": FIRST, "height": HEIGHT,
                 "avail_epoch_blocks": EB}, b


@posix_only
def test_registration_grace_at_block_15363(chain):
    height, epoch_blocks = 15363, 720
    newcomer = "dm1y5hu3qmg5ua484wqu7wzyc"
    miners = ["miner%02d" % i for i in range(40)] + [newcomer]
    chain.set(miners=[{"miner_id": mid} for mid in miners],
              params={"avail_epoch_blocks": str(epoch_blocks)},
              status={"latest_block_height": str(height), "earliest_block_height": "1", "catching_up": False},
              registered={mid: height if mid == newcomer else 14399 for mid in miners},
              epochs={mid: 20 for mid in miners[:18]})
    snapshot = cs.onchain_block()
    block = snapshot.public
    assert newcomer in snapshot.present_ids
    assert (block["height"], block["registered"], block["window_start"], block["present"]) == (15363, 41, 14400, 19)
    reports = [_posted(mid, [mid], proven=mid, machine=mid, cores=16) for mid in miners[:4] + [newcomer]]
    hardware = cs.aggregate(_store(*reports), snapshot)["present_hardware"]
    assert hardware["measured"] and hardware["cpu_cores_total"] == 64


@posix_only
def test_admission_expires_during_operator_rotation(chain, monkeypatch):
    now = [100000.]
    monkeypatch.setattr(cs.time, "time", lambda: now[0])
    chain.set(miners=[{"miner_id": "m", "operator": "A"}])
    assert cs._onchain_miner_operators() == {"m": "A"}
    chain.set(miners=None)
    now[0] += 48 * 3600
    assert cs._onchain_miner_operators() is None
    assert cs._onchain_miner_ids() == {"m"}
    chain.set(miners=[{"miner_id": "m", "operator": "B"}])
    assert cs._onchain_miner_operators() == {"m": "B"}


@posix_only
def test_onchain_invokes_the_cli_as_shipped(chain):
    chain.set(split_registry=True)
    cs.onchain_block()
    params = chain.calls("query jobs params")
    assert params and params[0].endswith("--node %s --output json" % chain.node), params
    pages = chain.calls("query jobs list-miner")
    assert len(pages) == 2 and "--page-key second" in pages[1]
    for calls in (params, pages):
        assert calls and all("--height %d" % HEIGHT in call for call in calls)


@posix_only
def test_a_mute_chain_is_not_measured_never_zero(mute_chain):
    mute_chain.set(miners=None, params=None)
    assert _unmeasured(cs.onchain_block().public)


@posix_only
def test_a_node_whose_rpc_does_not_answer_is_not_measured(mute_chain):
    # Without a synced height no state query may run.
    b = cs.onchain_block().public
    assert _unmeasured(b) and "status" in b["why"], b
    assert not mute_chain.calls("query jobs")


@posix_only
def test_an_unreadable_registry_is_not_measured(chain):
    chain.set(miners=None)
    b = cs.onchain_block().public
    assert _unmeasured(b) and "registry" in b["why"], b


@posix_only
@pytest.mark.parametrize("bad", [{"height": str(HEIGHT + 1)}, {"key": "YWJj"}, {"code": 1},
                                  {"value": "YWJj"}, {"value": "!!!"}],
                         ids=["height", "key", "code", "width", "base64"])
def test_an_incomplete_keeper_read_withholds_the_whole_snapshot(chain, bad):
    chain.set(bad_response=bad)
    snapshot = cs.onchain_block()
    assert _unmeasured(snapshot.public) and snapshot.present_ids is None


@posix_only
def test_a_node_catching_up_is_not_measured(chain):
    chain.set(status={"latest_block_height": str(HEIGHT), "earliest_block_height": "1", "catching_up": True})
    assert _unmeasured(cs.onchain_block().public)


@posix_only
def test_a_node_that_does_not_say_whether_it_catches_up_is_not_measured(chain):
    chain.set(status={"latest_block_height": str(HEIGHT), "earliest_block_height": "1"})
    assert _unmeasured(cs.onchain_block().public)


@posix_only
def test_disarmed_windows_are_not_counted_as_nobody_present(chain):
    chain.set(params={"min_stake": "1000000"})           # proto3: absent is 0, and 0 refuses every proof
    b = cs.onchain_block().public
    assert _unmeasured(b) and "avail_epoch_blocks" in b["why"], b


@posix_only
def test_no_node_configured_is_not_measured(chain, monkeypatch):
    monkeypatch.delenv("DENDRA_NODE")
    assert _unmeasured(cs.onchain_block().public)


@posix_only
def test_the_registry_page_limit_refuses_a_partial_snapshot(chain, monkeypatch):
    monkeypatch.setattr(cs, "ONCHAIN_MAX_PAGES", 0)
    assert _unmeasured(cs.onchain_block().public)


@posix_only
def test_slow_state_read_uses_the_remaining_budget(chain, monkeypatch):
    import final_season_chain as fsc
    clock = [time.monotonic()]
    real_get = fsc._get
    calls = []

    def delayed_value(url, timeout=10):
        if "/abci_query?" in url:
            calls.append(timeout)
            clock[0] += 2
        return real_get(url, timeout)

    # Advance only the registry reader's clock. The local node and the CLI still use real time.
    from types import SimpleNamespace
    monkeypatch.setattr(cs, "time", SimpleNamespace(monotonic=lambda: clock[0], time=time.time))
    monkeypatch.setattr(cs, "ONCHAIN_BUDGET_S", 3)
    monkeypatch.setattr(fsc, "_get", delayed_value)
    snapshot = cs.onchain_block()
    assert _unmeasured(snapshot.public) and snapshot.present_ids is None
    assert len(calls) == 2 and 0 < calls[1] < calls[0] <= 3


@posix_only
def test_a_spent_budget_starts_no_further_step(chain, monkeypatch):
    monkeypatch.setattr(cs, "ONCHAIN_BUDGET_S", 0.0)
    b = cs.onchain_block().public
    assert _unmeasured(b) and "budget" in b["why"], b
    assert not chain.calls("query jobs"), (
        "a step that finds the budget spent is not started")


@posix_only
def test_missing_old_and_recent_keeper_values(chain):
    chain.set(epochs={IDS[0]: HEIGHT // EB - 2, IDS[1]: HEIGHT // EB - 1},
              registered={IDS[2]: FIRST - 1, IDS[3]: FIRST, IDS[4]: HEIGHT})
    snapshot = cs.onchain_block()
    assert snapshot.present_ids == frozenset((IDS[1], IDS[3], IDS[4]))
    assert snapshot.public["present"] == 3


@posix_only
def test_no_qualifying_keeper_values_is_a_measured_zero(chain):
    chain.set(epochs={}, registered={})
    snapshot = cs.onchain_block()
    assert snapshot.public["measured"] and snapshot.public["present"] == 0
    assert snapshot.present_ids == frozenset()


@posix_only
def test_one_reading_serves_every_get_until_it_expires(chain, monkeypatch):
    a = cs.onchain_block().public
    b = cs.onchain_block().public
    monkeypatch.setattr(cs, "_onchain_miner_ids", lambda: pytest.fail("the snapshot already read the registry"))
    c = cs.aggregate({}).get("onchain")
    assert a == b == c and a["measured"] is True
    assert len(chain.calls("query jobs params")) == 1, "the chain is read once per ONCHAIN_CACHE_S, not once per GET"
    read_at, snapshot = cs._ONCHAIN
    cs._ONCHAIN = (read_at - cs.ONCHAIN_CACHE_S - 1, snapshot)
    cs.onchain_block()
    assert len(chain.calls("query jobs params")) == 2, "an expired reading is read again"


@posix_only
def test_over_http_the_onchain_block_and_its_metrics(chain, monkeypatch, tmp_path):
    srv, base = _serve(monkeypatch, tmp_path)
    try:
        a = json.loads(_get(base + "/capacity"))
        metrics = _get(base + "/metrics").splitlines()
    finally:
        srv.shutdown()
        srv.server_close()
    assert a["onchain"]["measured"] is True and (a["onchain"]["registered"], a["onchain"]["present"]) == (8, 4)
    for line in ("dendra_capacity_onchain_measured 1", "dendra_capacity_onchain_registered_miners 8",
                 "dendra_capacity_onchain_present_miners 4", "dendra_capacity_onchain_window_start %d" % FIRST):
        assert line in metrics, (line, metrics)


def test_the_onchain_provenance_says_read_not_declared(monkeypatch):
    t = _agg(monkeypatch)["_provenance"]["onchain"]
    for must in ("not declared", "`registered`", "`present`", "registration height", "`window_start`", "`avail_epoch_blocks`",
                 "`measured: false`", "not a zero"):
        assert must in t, must


@posix_only
def test_concurrent_get_keeps_its_blocks_hardware(chain, monkeypatch, tmp_path):
    from concurrent.futures import ThreadPoolExecutor
    import final_season_chain as fsc

    reading, retained, resume = threading.Event(), threading.Event(), threading.Event()
    real_status, real_view = fsc.status, cs.capacity_view
    def pause_refresh(rpc):
        reading.set()
        assert retained.wait(5)
        return real_status(rpc)

    def pause_cached_view(block):
        if reading.is_set() and not retained.is_set():
            retained.set()
            assert resume.wait(5)
        return real_view(block)

    def scenario(height, n):
        chain.set(status={"latest_block_height": str(height), "earliest_block_height": "1", "catching_up": False},
                  params={"avail_epoch_blocks": "20"},
                  epochs={mid: 5 for mid in IDS[:n]}, registered={mid: 1 for mid in IDS})

    def get():
        doc = json.loads(_get(base + "/capacity"))
        public, hardware = doc["onchain"], doc["present_hardware"]
        assert set(public) == {"height", "registered", "measured", "present", "window_start", "avail_epoch_blocks"}
        return public["height"], public["present"], hardware["measured"], hardware.get("cpu_cores_total")

    srv, base = _serve(monkeypatch, tmp_path)
    try:
        reports = [dict(_posted(mid, [mid], proven=mid), cpu_cores=16) for mid in IDS[:6]]
        cs._save({cs.storage_key(rep): cs._reduced(rep) for rep in reports})
        scenario(100, 1)
        assert get() == (100, 1, False, None)
        read_at, snapshot = cs._ONCHAIN
        cs._ONCHAIN = (read_at - cs.ONCHAIN_CACHE_S - 1, snapshot)
        scenario(101, 6)
        monkeypatch.setattr(fsc, "status", pause_refresh)
        monkeypatch.setattr(cs, "capacity_view", pause_cached_view)
        with ThreadPoolExecutor(max_workers=2) as pool:
            fresh = pool.submit(get)
            assert reading.wait(5)
            old = pool.submit(get)
            try:
                assert fresh.result(timeout=5) == (101, 6, True, 64)
            finally:
                resume.set()
            assert old.result(timeout=5) == (100, 1, False, None)
    finally:
        resume.set()
        srv.shutdown()
        srv.server_close()

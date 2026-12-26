import base64
import contextlib
import importlib
import importlib.util
import inspect
import json
import os
import socketserver
import sys
import threading
import tracemalloc
from http.server import BaseHTTPRequestHandler
from pathlib import Path
from unittest import mock
from urllib.error import HTTPError
from urllib.parse import parse_qsl, urlsplit

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import the_proof as proof


def test_private_event_reader_restores_audit_outcomes(monkeypatch):
    status = {"node_info": {"network": "dendra"}, "sync_info": {
        "earliest_block_height": "1", "earliest_block_hash": "a", "latest_block_height": "9",
    }}
    jobs = [{"id": "drawn", "state": "open+paid+resolved+unwound"},
            {"id": "verified", "state": "open+paid+disputed+resolved+quorum"}]
    deferred = {"job_ids": [], "audits_opened": 2}

    def public_rpc(path, params):
        if path == "/status":
            return status
        raise HTTPError(path, 403, "refused", None, None)

    def private_rpc(path, params):
        if path == "/status":
            return status
        if path == "/block_search":
            query = params["query"]
            return {"total_count": "0" if "audit_draw_deferred.unwound" in query else "1"}
        pytest.fail(path)

    monkeypatch.setattr(proof, "_rpc_get", public_rpc)
    monkeypatch.setenv("DENDRA_PROOF_EVENT_SOCKET", "/private/rpc.sock")
    monkeypatch.setattr(proof, "socket_rpc_reader", lambda socket_path: private_rpc)
    origin = proof._read_proof_unwind_origin(jobs, 9, 9)
    assert proof.build_proof(jobs, {}, {}, 9, deferred=deferred, unwind_origin=origin)["audit_outcomes"][
        "verified"] == 1
    monkeypatch.delenv("DENDRA_PROOF_EVENT_SOCKET")
    origin = proof._read_proof_unwind_origin(jobs, 9, 9)
    assert proof.build_proof(jobs, {}, {}, 9, deferred=deferred, unwind_origin=origin)["audit_outcomes"][
        "verified"] is None


def test_host_payer_declaration_covers_history_only_with_both_matching_signers():
    from modea.cosmos_addr import bech32_encode

    chat, old_chat, work = (bech32_encode("dendra", [i] * 32) for i in range(3))
    raw = json.dumps({"chat": [chat, old_chat], "workload": [work], "through_height": "until_rotation"})
    assert proof._project_payers(raw, chat, work, 8000) == ([chat, old_chat], [work])
    assert proof._project_payers(raw, old_chat, work, 8000) is None
    assert proof._project_payers(raw, chat, None, 8000) is None


def test_audit_window_uses_block_time_and_only_returns_aggregates():
    audit = importlib.import_module("proof_audits")
    cutoff = 100000 - audit.DAY_S
    times = {1: cutoff - 20, 2: cutoff, 3: cutoff + 1203, 4: 100000}
    assert audit.first_window_height(1, 4, 100000, times.__getitem__) == 2
    models = {"job-a": ("judge-a", "embed-a"), "job-b": ("judge-a", "embed-a")}
    events = [
        ("audit_requested", {"job_id": "job-a", "committee": "miner-a,miner-b"}),
        ("audit_round_opened", {"job_id": "job-a", "committee": "miner-a,miner-c", "replacements": "miner-c"}),
        ("verdict_sealed", {}),
        ("verdict_revealed", {"vote": "VERDICT_VOTE_VALID"}),
        ("verdict_revealed", {"vote": "VERDICT_VOTE_ABSTAIN"}),
        ("audit_draw_deferred", {"job_id": "job-b", "eligibles": "1", "floor": "4"}),
        ("audit_draw_deferred", {"job_id": "job-b", "eligibles": "2", "floor": "4"}),
        ("audit_retention_unwound", {"job_id": "job-b"}),
    ]
    counts, eligible, unwinds = audit._tally(events, models)
    measured = audit._summary(counts, eligible, unwinds, {"job-b"}, models)
    assert measured == {"seats_assigned": 3, "seats_committed": 1, "seats_revealed": 2,
                        "verdicts": {"valid": 1, "invalid": 0, "abstained": 1},
                        "unwound_without_jury": 1,
                        "eligible_by_model": [{"judge_model": "judge-a", "embedding_model": "embed-a",
                                               "eligible": 2, "quorum_required": 4}]}
    assert "miner-" not in json.dumps(measured) and "job-" not in json.dumps(measured)
    assert audit._summary(counts, eligible, unwinds, None, models)["unwound_without_jury"] is None


def test_judges_are_present_with_a_recent_proof_or_registration_at_the_listed_height():
    audit = importlib.import_module("proof_audits")
    miners = [{"miner_id": mid} for mid in ("proof", "new", "old", "worker")]

    def rest(path, timeout, *, height):
        assert height == 100
        if path.endswith("/params"):
            return {"params": {"avail_epoch_blocks": "10", "audit_min_quorum": "4"}}
        return {} if path.endswith("/worker") else {"declared": True}

    values = {"miner_last_present_epoch/value/proof": 9, "miner_registered_height/value/new": 90,
              "miner_registered_height/value/old": 80}

    def rpc(route, params):
        assert route == "/abci_query" and params["height"] == "100"
        key = bytes.fromhex(params["data"][2:])
        val = values.get(key.decode())
        return {"response": {"height": "100", "key": base64.b64encode(key).decode(),
                             "value": base64.b64encode(val.to_bytes(8, "big")).decode() if val is not None else None}}

    assert audit.judge_snapshot(100, miners, rest, rpc) == {
        "read_at_height": 100, "judges_declared": 3, "judges_present": 2, "quorum_required": 4,
    }
    assert audit.judge_snapshot(100, miners, rest, lambda *_: {})["judges_present"] is None


class AuditChain:
    """A node read one block at a time. It has no event search: asked for every event of one name, a node walks
    every row the index holds of it since the genesis, however short the range of heights it is asked for."""

    def __init__(self, times, blocks):
        self.times, self.blocks, self.read = times, blocks, []
        self.network, self.sync, self.header = "dendra", {}, {}

    def __call__(self, path, params):
        from datetime import datetime, timezone
        if path == "/status":
            return {"node_info": {"network": self.network}, "sync_info": {
                "earliest_block_height": "1", "latest_block_height": str(max(self.times)),
                "earliest_block_hash": "first", **self.sync}}
        if path == "/header":
            h = int(params["height"])
            return {"header": {"chain_id": "dendra", "height": str(h),
                               "time": datetime.fromtimestamp(self.times[h], timezone.utc).isoformat(),
                               **self.header}}
        assert path == "/block_results", f"{path} is not the read of one block"
        h = int(params["height"])
        self.read.append(h)
        return {"height": str(h), "finalize_block_events": None, "txs_results": None, **self.blocks.get(h, {})}


def event(kind, **attrs):
    return {"type": kind, "attributes": [{"key": k, "value": v} for k, v in attrs.items()]}


def vote(name, **result):
    return {**result, "events": [event("message", sender="j1"), event("verdict_revealed", job_id="job-a", vote=name)]}


MODELS = {"job-a": ("judge-a", "embed-a")}
ONE_VOTE = {"txs_results": [vote("VERDICT_VOTE_VALID")]}


@contextlib.contextmanager
def private_socket(node):
    """The node behind the private Unix socket, as the service reads it. The replies are written beforehand."""
    replies = {}

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def do_GET(self):
            url = urlsplit(self.path)
            body = replies.get(self.path) or json.dumps({"result": node(url.path, dict(parse_qsl(url.query)))}).encode()
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *args):
            pass

    path = f"\0dendra-proof-test-{os.getpid()}-{id(node)}"      # a name, not a file: no path is too long for it
    with socketserver.UnixStreamServer(path, Handler) as server:
        server.handle_error = lambda *_: None                       # a reply that is refused is not read to its end
        threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()
        try:
            yield path, replies
        finally:
            server.shutdown()


def day_of(audit, blocks, count=6):
    """`count` blocks: the first one is older than a day, the others are inside the window."""
    times = {h: 100000 - audit.DAY_S + (h - 2) * 10 for h in range(1, count)}
    return AuditChain({**times, count: 100000}, blocks)


def chk_the_window_is_read_block_by_block(audit):
    node = day_of(audit, {
        1: {"finalize_block_events": [event("audit_requested", job_id="job-z", committee="j1")]},
        2: {"finalize_block_events": [event("audit_requested", job_id="job-a", committee="j1,j2,j3,j4"),
                                      event("coin_received", amount="1")]},
        4: {"txs_results": [vote("VERDICT_VOTE_INVALID"), vote("VERDICT_VOTE_VALID", code=0)]},
    })
    out = audit.read_window(node, 6, MODELS, set(), {}, lambda: 0)
    assert (out["from_height"], out["through_height"]) == (2, 6)
    assert (out["seats_assigned"], out["seats_revealed"]) == (4, 2)
    assert out["verdicts"] == {"valid": 1, "invalid": 1, "abstained": 0}
    assert out["eligible_by_model"] == [{"judge_model": "judge-a", "embedding_model": "embed-a",
                                         "eligible": None, "quorum_required": None}]
    assert node.read == [2, 3, 4, 5, 6]


def chk_a_refused_transaction_counts_for_nothing(audit):
    node = day_of(audit, {3: {"txs_results": [vote("VERDICT_VOTE_VALID", code=5), vote("VERDICT_VOTE_VALID")]}})
    assert audit.read_window(node, 6, MODELS, set(), {}, lambda: 0)["seats_revealed"] == 1


def chk_an_event_without_its_field_is_no_observation(audit):
    node = day_of(audit, {
        3: {"finalize_block_events": [event("audit_draw_deferred", job_id="job-a", eligibles="7", floor="4")]},
        4: {"finalize_block_events": [event("audit_draw_deferred", job_id="job-a", unwound="true"),
                                      event("audit_round_opened", job_id="job-a", committee="j1")]},
    })
    out = audit.read_window(node, 6, MODELS, set(), {}, lambda: 0)
    assert out["seats_assigned"] == 0 and out["eligible_by_model"][0]["eligible"] == 7


def chk_a_block_that_is_not_read_is_no_quiet_block(audit):
    for wrong in ({"height": "3"}, {"txs_results": 7}):
        with pytest.raises((KeyError, TypeError, ValueError)):
            audit.read_window(day_of(audit, {4: wrong}), 6, MODELS, set(), {}, lambda: 0)
    for name in ("finalize_block_events", "txs_results"):
        node = day_of(audit, {})

        def rpc(path, params, node=node, name=name):
            doc = node(path, params)
            doc.pop(name, None)
            return doc
        with pytest.raises((KeyError, TypeError, ValueError)):
            audit.read_window(rpc, 6, MODELS, set(), {}, lambda: 0)


def chk_a_long_window_is_read_over_several_builds(audit):
    blocks = {h: {"txs_results": [vote("VERDICT_VOTE_VALID")]} for h in range(1, 41)}
    node, cache, now, builds, out = day_of(audit, blocks, count=40), {}, [0.0], 0, None

    def clock():
        now[0] += 1
        return now[0]
    while out is None:
        out, builds = audit.read_window(node, 40, MODELS, set(), cache, clock), builds + 1
        assert builds < 40, "the window never ends"
    assert builds > 1, "one build read everything whatever its time"
    assert node.read == list(range(2, 41)), "a block is read once, in order"
    assert out["seats_revealed"] == 39


def chk_the_next_build_reads_the_new_blocks_only(audit):
    blocks = {h: {"txs_results": [vote("VERDICT_VOTE_VALID")]} for h in range(1, 8)}
    node, cache = day_of(audit, blocks), {}
    assert audit.read_window(node, 6, MODELS, set(), cache, lambda: 0)["seats_revealed"] == 5
    node.read.clear()
    node.times[7] = node.times[6] + 15               # the two oldest blocks leave the day
    out = audit.read_window(node, 7, MODELS, set(), cache, lambda: 0)
    assert node.read == [7]
    assert (out["from_height"], out["seats_revealed"]) == (4, 4)


def chk_a_block_that_failed_is_read_again(audit):
    node, cache = day_of(audit, {3: ONE_VOTE, 4: {**ONE_VOTE, "height": "3"}, 5: ONE_VOTE}), {}
    with pytest.raises(ValueError):
        audit.read_window(node, 6, MODELS, set(), cache, lambda: 0)
    node.blocks[4] = ONE_VOTE
    assert audit.read_window(node, 6, MODELS, set(), cache, lambda: 0)["seats_revealed"] == 3
    assert node.read == [2, 3, 4, 4, 5, 6]


def chk_a_height_that_goes_back_is_read_again(audit):
    node, cache = day_of(audit, {h: ONE_VOTE for h in range(2, 7)}), {}
    assert audit.read_window(node, 6, MODELS, set(), cache, lambda: 0)["seats_revealed"] == 5
    out = audit.read_window(node, 5, MODELS, set(), cache, lambda: 0)
    assert (out["through_height"], out["seats_revealed"]) == (5, 4), "a block above the height is counted"


def chk_another_chain_is_read_from_its_start(audit):
    node, cache = day_of(audit, {4: ONE_VOTE}), {}
    assert audit.read_window(node, 6, MODELS, set(), cache, lambda: 0)["seats_revealed"] == 1
    node.blocks, node.sync = {}, {"earliest_block_hash": "another"}
    assert audit.read_window(node, 6, MODELS, set(), cache, lambda: 0)["seats_revealed"] == 0


def chk_a_pause_longer_than_a_day_leaves_nothing_behind(audit):
    node, cache = day_of(audit, {h: ONE_VOTE for h in range(1, 13)}), {}
    audit.read_window(node, 6, MODELS, set(), cache, lambda: 0)
    node.read.clear()
    node.times.update({7: 100010, 8: 100020})
    node.times.update({h: 100000 + 2 * audit.DAY_S + (h - 9) * 10 for h in range(9, 13)})
    out = audit.read_window(node, 12, MODELS, set(), cache, lambda: 0)
    assert (out["from_height"], out["seats_revealed"], node.read) == (9, 4, [9, 10, 11, 12])


def chk_a_node_without_the_whole_day_gives_no_figure(audit):
    node = day_of(audit, {4: ONE_VOTE})
    node.sync = {"earliest_block_height": "3"}           # the first block it keeps is 10 s inside the day
    assert audit.read_window(node, 6, MODELS, set(), {}, lambda: 0) is None and node.read == []
    node.sync = {"earliest_block_height": "2"}           # it keeps the day, to the second
    out = audit.read_window(node, 6, MODELS, set(), {}, lambda: 0)
    assert out is not None and out["seats_revealed"] == 1


def chk_a_node_behind_the_listing_gives_no_figure(audit):
    node = day_of(audit, {4: ONE_VOTE})
    node.sync = {"latest_block_height": "5"}
    assert audit.read_window(node, 6, MODELS, set(), {}, lambda: 0) is None and node.read == []


def chk_another_network_gives_no_figure(audit):
    node = day_of(audit, {4: ONE_VOTE})
    node.network = "dendra-test"
    assert audit.read_window(node, 6, MODELS, set(), {}, lambda: 0) is None and node.read == []


def chk_the_header_of_another_block_is_refused(audit):
    for wrong in ({"height": "5"}, {"chain_id": "dendra-test"}):
        node = day_of(audit, {})
        node.header = wrong
        with pytest.raises(ValueError):
            audit.read_window(node, 6, MODELS, set(), {}, lambda: 0)


def chk_the_last_deferral_of_a_model_is_the_one_shown(audit):
    node = day_of(audit, {h: {"finalize_block_events": [
        event("audit_draw_deferred", job_id="job-a", eligibles=n, floor="4")]} for h, n in ((3, "7"), (5, "2"))})
    assert audit.read_window(node, 6, MODELS, set(), {}, lambda: 0)["eligible_by_model"][0]["eligible"] == 2


def chk_a_sealed_verdict_is_a_seat_committed(audit):
    node = day_of(audit, {3: {"txs_results": [{"events": [event("verdict_sealed", job_id="job-a")]}]}})
    out = audit.read_window(node, 6, MODELS, set(), {}, lambda: 0)
    assert (out["seats_committed"], out["seats_revealed"]) == (1, 0)


def chk_a_block_that_pays_thousands_of_accounts_is_read(audit):
    paid = [event("coin_received", receiver="a" * 45, amount="1udndr", msg_index="0")] * 40000
    node = day_of(audit, {3: {"txs_results": [{"events": paid}, *ONE_VOTE["txs_results"]]}})
    big = json.dumps({"result": node("/block_results", {"height": "3"})}).encode()
    node.read.clear()
    assert audit.REPLY_LIMIT < len(big) < audit.BLOCK_LIMIT, len(big)
    with private_socket(node) as (path, replies):
        replies["/block_results?height=3"] = big
        rpc = audit.socket_rpc_reader(path)
        assert audit.read_window(rpc, 6, MODELS, set(), {}, lambda: 0)["seats_revealed"] == 1
        assert node.read == [2, 4, 5, 6]
        tracemalloc.start()
        try:
            rpc("/block_results", {"height": "3"})
            peak = tracemalloc.get_traced_memory()[1]
        finally:
            tracemalloc.stop()
    assert peak < 3 * len(big), f"{peak} bytes to read a reply of {len(big)}"


def chk_a_reply_beyond_its_limit_is_refused(audit):
    node = day_of(audit, {})
    with private_socket(node) as (path, _):
        rpc = audit.socket_rpc_reader(path)
        for name, route, params in (("BLOCK_LIMIT", "/block_results", {"height": "3"}), ("REPLY_LIMIT", "/status", {})):
            size = len(json.dumps({"result": node(route, params)}))
            with mock.patch.object(audit, name, size):
                assert rpc(route, params) == node(route, params)
            with mock.patch.object(audit, name, size - 1), pytest.raises(ValueError, match="exceeds its limit"):
                rpc(route, params)


WINDOW_CHECKS = {name[4:]: fn for name, fn in sorted(globals().items()) if name.startswith("chk_")}

# (id, text of proof_audits.py to replace once, its replacement, the check that must then fail)
WINDOW_FAULTS = [
    ("refused-transaction-counted", 'if _uint(result.get("code", 0)) == 0:', "if True:",
     "a_refused_transaction_counts_for_nothing"),
    ("field-not-looked-at", "if field in attrs:", "if True:", "an_event_without_its_field_is_no_observation"),
    ("answer-for-another-block", 'if _uint(block["height"]) != height:', "if False:",
     "a_block_that_is_not_read_is_no_quiet_block"),
    ("missing-events-read-as-none", 'block["finalize_block_events"] or ()',
     'block.get("finalize_block_events") or ()', "a_block_that_is_not_read_is_no_quiet_block"),
    ("missing-transactions-read-as-none", 'block["txs_results"] or ()', 'block.get("txs_results") or ()',
     "a_block_that_is_not_read_is_no_quiet_block"),
    ("transactions-not-read", "if event[\"type\"] in TX_EVENTS:", "if False:",
     "the_window_is_read_block_by_block"),
    ("no-time-limit", "if clock() >= deadline:", "if False:", "a_long_window_is_read_over_several_builds"),
    ("part-of-the-window-published", "        if clock() >= deadline:\n            return None",
     "        if clock() >= deadline:\n            break", "a_long_window_is_read_over_several_builds"),
    ("blocks-read-again", 'cache["through"] = h\n', "pass\n", "the_next_build_reads_the_new_blocks_only"),
    ("old-blocks-kept", "        if h < start:\n            del blocks[h]", "        if h < start:\n            pass",
     "the_next_build_reads_the_new_blocks_only"),
    ("failed-block-skipped", "        events = list(_block_events(rpc, h))\n",
     "        cache[\"through\"] = h\n        events = list(_block_events(rpc, h))\n",
     "a_block_that_failed_is_read_again"),
    ("blocks-above-the-height-kept", '<= cache["through"] <= height:', '<= cache["through"]:',
     "a_height_that_goes_back_is_read_again"),
    ("another-chain-kept", 'if cache.get("chain") != chain or not', 'if "chain" not in cache or not',
     "another_chain_is_read_from_its_start"),
    ("old-memory-resumed", 'or not start - 1 <= cache["through"] <= height:', 'or cache["through"] > height:',
     "a_pause_longer_than_a_day_leaves_nothing_behind"),
    ("short-node-accepted", "if oldest != 1 and block_time(oldest) > end - DAY_S:", "if False:",
     "a_node_without_the_whole_day_gives_no_figure"),
    ("day-to-the-second-refused", "block_time(oldest) > end - DAY_S", "block_time(oldest) >= end - DAY_S",
     "a_node_without_the_whole_day_gives_no_figure"),
    ("node-behind-accepted", ' or _uint(sync["latest_block_height"]) < height:', ":",
     "a_node_behind_the_listing_gives_no_figure"),
    ("any-network-accepted", 'if status["node_info"]["network"] != "dendra" or', "if",
     "another_network_gives_no_figure"),
    ("header-not-compared", 'if header["chain_id"] != "dendra" or _uint(header["height"]) != h:', "if False:",
     "the_header_of_another_block_is_refused"),
    ("oldest-deferral-shown", "for h in sorted(blocks):", "for h in sorted(blocks, reverse=True):",
     "the_last_deferral_of_a_model_is_the_one_shown"),
    ("sealed-verdicts-lost", 'if event["type"] in TX_EVENTS:', 'if event["type"] == "verdict_revealed":',
     "a_sealed_verdict_is_a_seat_committed"),
    ("a-block-held-to-the-common-limit", "limit = BLOCK_LIMIT if whole_block else REPLY_LIMIT", "limit = REPLY_LIMIT",
     "a_block_that_pays_thousands_of_accounts_is_read"),
    ("every-event-of-a-block-kept", "        return OTHER_EVENT\n", "        return doc\n",
     "a_block_that_pays_thousands_of_accounts_is_read"),
    ("votes-dropped-with-the-rest", ' and doc["type"] not in TX_EVENTS:', ":",
     "a_block_that_pays_thousands_of_accounts_is_read"),
    ("reply-of-any-size", "if len(raw) > limit:", "if False:", "a_reply_beyond_its_limit_is_refused"),
    ("block-limit-for-every-reply", "limit = BLOCK_LIMIT if whole_block else REPLY_LIMIT", "limit = BLOCK_LIMIT",
     "a_reply_beyond_its_limit_is_refused"),
]


@pytest.mark.parametrize("name", sorted(WINDOW_CHECKS))
def test_the_audit_window(name):
    WINDOW_CHECKS[name](importlib.import_module("proof_audits"))


@pytest.mark.parametrize("tag,old,new,check", WINDOW_FAULTS, ids=[f[0] for f in WINDOW_FAULTS])
def test_a_deliberate_fault_of_the_audit_window_is_caught(tag, old, new, check, tmp_path):
    text = inspect.getsource(importlib.import_module("proof_audits"))
    assert text.count(old) == 1, f"{tag}: the text to replace occurs {text.count(old)} times in proof_audits.py"
    path = tmp_path / "proof_audits_fault.py"
    path.write_text(text.replace(old, new), encoding="utf-8")
    spec = importlib.util.spec_from_file_location("proof_audits_" + tag.replace("-", "_"), path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    with pytest.raises((AssertionError, KeyError, ValueError, pytest.fail.Exception)):
        WINDOW_CHECKS[check](mod)

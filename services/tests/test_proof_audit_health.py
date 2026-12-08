import base64
import importlib
import json
import sys
from pathlib import Path
from urllib.error import HTTPError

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


def test_24_hour_reader_follows_the_event_index_and_preserves_a_missing_observation():
    audit = importlib.import_module("proof_audits")
    from datetime import datetime, timezone

    start = 100000 - audit.DAY_S
    hashes = (("before", start - 1), ("edge", start), ("head", 100000))

    def event(kind, **attrs):
        return {"type": kind, "attributes": [{"key": k, "value": v} for k, v in attrs.items()]}

    def rpc(path, params):
        if path == "/status":
            return {"node_info": {"network": "dendra"}, "sync_info": {
                "earliest_block_height": "1", "latest_block_height": "3", "earliest_block_hash": hashes[0][0],
            }}
        if path == "/header":
            h = int(params["height"])
            return {"header": {"chain_id": "dendra", "height": str(h),
                               "time": datetime.fromtimestamp(hashes[h - 1][1], timezone.utc).isoformat()}}
        if path == "/block_search":
            query = params["query"]
            if "block.height = 3" in query:
                return {"total_count": "1"}
            assert "block.height >= 2 AND block.height <= 3" in query
            if "audit_requested.committee" in query:
                return {"total_count": "1", "blocks": [{"block": {"header": {"height": "2"}}}]}
            return {"total_count": "0"}
        if path == "/block_results":
            assert params["height"] == "2"
            return {"height": "2", "finalize_block_events": [
                event("audit_requested", job_id="job-a", committee="j1,j2,j3,j4"),
            ]}
        assert path == "/tx_search"
        assert "tx.height >= 2 AND tx.height <= 3" in params["query"]
        if "verdict_revealed.job_id" in params["query"]:
            return {"total_count": "1", "txs": [{"height": "3", "hash": "AB", "tx_result": {
                "events": [event("verdict_revealed", job_id="job-a", vote="VERDICT_VOTE_INVALID")],
            }}]}
        return {"total_count": "0"}

    model = {"job-a": ("judge-a", "embed-a")}
    out = audit.read_window(rpc, 3, model, set(), {}, lambda: 0)
    assert out["from_height"] == 2 and out["through_height"] == 3
    assert out["seats_assigned"] == 4 and out["seats_revealed"] == out["verdicts"]["invalid"] == 1
    assert out["eligible_by_model"] == [{"judge_model": "judge-a", "embedding_model": "embed-a",
                                         "eligible": None, "quorum_required": None}]
    assert audit.read_window(lambda path, p: {"total_count": "0"} if path == "/block_search" else rpc(path, p),
                             3, model, set(), {}, lambda: 0) is None

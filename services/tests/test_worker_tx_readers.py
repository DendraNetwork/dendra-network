"""The three transaction readings through the shipped workers and their CLI boundary."""
import json
import os
import re
import subprocess
import sys
from pathlib import Path
from types import SimpleNamespace

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
REPO = Path(os.environ.get("DENDRA_REPO") or Path(__file__).resolve().parents[3])
import miner as md
import judge_worker as jw
import reveal_worker as rw
from modea import chain_answers as answers, owner_tx

H = "AB" * 32
OTHER = "CD" * 32
DUPLICATE = "failed to execute message; message index: 0: index already set: invalid request"


def response(**fields):
    return json.dumps({"height": "0", "txhash": H, **fields})


@pytest.mark.parametrize("module", [md, jw])
@pytest.mark.parametrize("text,expected", [(response(), 0), (response(code=0), 0),
                                          (response(code=18), 18), (response(code="11"), 11)])
def test_code_known_yes_and_no(module, text, expected):
    assert module._tx_code(text) == expected


@pytest.mark.parametrize("module", [md, jw])
@pytest.mark.parametrize("text", ["", "{}", "[]", "{broken", "Error: unavailable", 'null',
                                'code: 0\ntxhash: ' + H, '{"code":0}',
                                response(txhash="AB"), response(code=None), response(code=True),
                                response(code=-1), response(code=2**32), response(code="bad"),
                                response(code=1.5), response() + " diagnostics",
                                json.dumps({"message": {"txhash": H, "code": 0}})])
def test_code_unknown_never_succeeds(module, text):
    assert module._tx_code(text) is None
    assert module._ok(text) is False


@pytest.mark.parametrize("text,expected", [(response(), True), (response(code=7), False), ("{}", None)])
def test_reveal_ok_requires_a_read_zero(text, expected):
    assert rw._tx_ok(text) is expected


@pytest.mark.parametrize("module", [md, jw, rw])
def test_commands_request_json_before_operands(module, monkeypatch):
    seen = []
    monkeypatch.setattr(module, "_node", lambda: [])
    monkeypatch.setattr(module._cid, "chain_id", lambda *a: "bench")
    monkeypatch.setattr(module, "_keyring", lambda: SimpleNamespace(flags=lambda: [], stdin=lambda: ""))
    monkeypatch.setattr(module, "run", lambda cmd, *a, **kw: seen.append(cmd) or response())
    module.tx_from("miner", "create-commit", "key", "-123", "1", "result")
    cmd = seen[0]
    assert cmd[cmd.index("--output") + 1] == "json"
    assert cmd.index("--output") < cmd.index("--")
    assert cmd[cmd.index("--") + 1:] == ["key", "-123", "1", "result"]


@pytest.mark.parametrize("module", [md, jw, rw])
def test_transaction_stdout_is_separate_from_diagnostics(module, monkeypatch):
    monkeypatch.setattr(module.subprocess, "run", lambda *a, **kw: SimpleNamespace(
        returncode=0, stdout=response(), stderr="gas estimate: 92393\nWARNING: sonic\n"))
    assert answers.tx_code(module.run(["dendrad", "tx", "jobs"])) == 0
    # Query output has the same separate stdout boundary.
    assert answers.tx_code(module.run(["dendrad", "query", "tx", H])) == 0


@pytest.mark.parametrize("text,code,reason", [(response(), 0, ""),
    (response(code=18, raw_log=DUPLICATE), 18, DUPLICATE), ("{}", None, ""),
    (response(code=7, events=[{"type": "index already set"}], raw_log="out of gas"), 7, "out of gas"),
    (response(code=7, raw_log="a quoted \"reason\"\nsecond line"), 7, 'a quoted "reason"\nsecond line')])
def test_reason_is_a_field(text, code, reason):
    assert jw.tx_reason(text) == (code, reason)
    if reason:
        assert md._tx_err(text) == reason


@pytest.mark.parametrize("block,expected", [(response(height="42"), (42, 0)),
    (response(height="42", code=11), (42, 11)), (response(height="42", code="x"), (42, None)),
    ("{}", (0, None)), (response(height="42", txhash=OTHER), (0, None)),
    (response(height=True), (0, None)), (response(height=None), (0, None)),
    (response(height="0"), (0, None)), (response(height="-1"), (0, None))])
def test_miner_fate_matches_the_requested_hash(monkeypatch, block, expected):
    calls = []
    monkeypatch.setattr(md, "run", lambda cmd, **kw: calls.append(cmd) or block)
    monkeypatch.setattr(md.time, "sleep", lambda s: None)
    assert md.tx_fate(response(), timeout=2) == expected
    assert calls[0][calls[0].index("--output") + 1] == "json"


@pytest.mark.parametrize("broadcast,expected", [(response(code=7), (0, 7)), ("{}", (0, None))])
def test_miner_unaccepted_broadcast_never_polls(monkeypatch, broadcast, expected):
    monkeypatch.setattr(md, "run", lambda *a: pytest.fail("unexpected inclusion query"))
    assert md.tx_fate(broadcast) == expected


@pytest.mark.parametrize("block,expected", [(response(height="42"), True),
    (response(height="42", code=11), False), (response(height="42", code="x"), None),
    ("{}", None), (response(height="42", txhash=OTHER), None)])
def test_miner_on_chain_has_three_readings(monkeypatch, block, expected):
    monkeypatch.setattr(md, "run", lambda *a, **kw: block)
    assert md._tx_on_chain(H) is expected


@pytest.mark.parametrize("block,expected", [(response(height="42"), True),
    (response(height="42", code=11), False), (response(height="42", code="x"), None), ("{}", None)])
def test_judge_confirmation_has_three_readings(monkeypatch, block, expected):
    calls = []
    monkeypatch.setattr(jw, "run", lambda cmd, **kw: calls.append(cmd) or block)
    monkeypatch.setattr(jw.time, "sleep", lambda s: None)
    ok, included = jw._confirm_tx_text(response(), timeout=2)
    assert ok is expected
    assert included == (block if block != "{}" else "")
    assert calls[0][calls[0].index("--output") + 1] == "json"


def test_judge_inclusion_rejects_another_hash(monkeypatch):
    sequence = iter([response(height="9", txhash=OTHER), response(height="10")])
    monkeypatch.setattr(jw, "run", lambda *a, **kw: next(sequence))
    monkeypatch.setattr(jw.time, "sleep", lambda s: None)
    assert jw._tx_inclusion(response(), timeout=2) == response(height="10")


@pytest.mark.parametrize("module", [md, jw])
def test_query_failure_stays_unknown_and_bounded(module, monkeypatch):
    calls = []

    def fail(cmd, **kw):
        calls.append(cmd)
        raise subprocess.CalledProcessError(1, cmd, "", "Error: tx not found")

    monkeypatch.setattr(module, "run", fail)
    monkeypatch.setattr(module.time, "sleep", lambda s: None)
    if module is md:
        assert module.tx_fate(response(), timeout=2) == (0, None)
        assert len(calls) == 2
        assert module._tx_on_chain(H) is None
    else:
        assert module._confirm_tx_text(response(), timeout=2) == (None, "")
        assert len(calls) == 2


@pytest.mark.parametrize("block,state", [(response(height="9"), "anchored"),
    (response(height="9", code=11, raw_log="out of gas"), "refused"),
    (response(height="9", code="unread", raw_log=DUPLICATE), "unconfirmed"),
    ("{}", "unconfirmed"), ("unread", "unconfirmed")])
def test_included_verdict_unknown_is_unconfirmed(block, state):
    assert jw.verdict_post_outcome(response(), include=lambda out: block)[0] == state


@pytest.mark.parametrize("text,expected", [(response(), True),
    (response(code=18, raw_log=DUPLICATE), True),
    (response(code=18, raw_log="index already set: invalid request"), True),
    (response(code=18, raw_log="account already exists"), False),
    (response(code=18, raw_log="model already registered"), False),
    (response(code=18, raw_log="index already set aside: invalid request"), False),
    (response(code=18, raw_log="index already set: unauthorized"), False),
    (response(code=18, raw_log="other error", events=[{"type": DUPLICATE}]), False),
    ("Error: commit already exists", None), ("{}", None),
    (response(code=None, raw_log=DUPLICATE), None)])
def test_marker_accepts_only_the_chain_duplicate(monkeypatch, text, expected):
    monkeypatch.setattr(rw.relay, "put", lambda *a: True)
    monkeypatch.setattr(rw, "tx_from", lambda *a, **kw: text)
    assert rw.anchor_marker("m1", "unused", 3, ["j1"])[0] is expected


@pytest.mark.parametrize("text,expected", [('{"params":{"min_stake":"42"}}', {"min_stake": "42"}),
    ('{"params":{}}', {}), ('{}', None), ('{"params":null}', None),
    ('params:\n  min_stake: "42"', None), ('{"params":{}} trailing', None)])
def test_params_requires_the_requested_document(text, expected):
    assert md._params_doc(text) == expected


@pytest.mark.parametrize("module", [jw, rw])
@pytest.mark.parametrize("state,expected", [("open+disputed", True), ("disputed", True),
    ("open+disputed+resolved", False), ("open+undisputed", False),
    ("open+disputed_extra", False), ("open+disputed+resolved_later", True)])
def test_dispute_uses_complete_markers(module, state, expected):
    assert module.is_disputed(state) is expected


def chain_markers():
    keeper = REPO / "chain/x/jobs/keeper"
    markers = set()
    for path in keeper.glob("*.go"):
        if path.name.endswith("_test.go"):
            continue
        text = re.sub(r"(?s)/\*.*?\*/|//[^\n]*", "", path.read_text(encoding="utf-8"))
        for match in re.finditer(r'\b\w+\.State\s*\+?=([^\n]+)|\bState:\s*("[^"]*")', text):
            for literal in re.findall(r'"([^"\n]*)"', match.group(1) or match.group(2)):
                markers.update(filter(None, literal.split("+")))
    # No keeper message writes "+verified" since G154 (the cosine left the chain).
    assert markers == {"open", "paid", "settled", "finalized", "optimistic", "disputed",
                       "resolved", "clawed", "quorum", "vindicated", "expired", "refunded", "adjudicated", "unwound",
                       "judgerevoked"}
    assert not [(a, b) for a in markers for b in markers if a != b and a in b]
    return markers


@pytest.mark.parametrize("text,expected", [('{"gas_info":{"gas_used":"92393"},"result":{}}', 147829),
    ('{"gas_info":{}}', 1), ('{"gas_info":{"gas_used":0}}', 1),
    ('{"gas_info":{"gas_used":true}}', None), ('{"gas_info":{"gas_used":null}}', None),
    ('{"gas_info":{"gas_used":"bad"}}', None), ('{"gas_info":{"gas_used":-1}}', None),
    (json.dumps({"gas_info": {"gas_used": str(2**64)}}), None),
    ('{}', None), ('{"gas_info":null}', None), ('[]', None),
    ("gas estimate: 92393\n", None), ('{"error":"gas estimate: 92393"}', None),
    ('{"gas_info":{"gas_used":"92393"}} trailing', None)])
def test_simulation_reads_only_the_sdk_gas_field(text, expected):
    assert owner_tx.gas_from_simulation(text) == expected


@pytest.mark.parametrize("simulation,rc,ok", [('{"gas_info":{"gas_used":"92393"},"result":{}}', 0, True),
    ('{"gas_info":{}}', 0, True), ('Error: invalid request', 1, False), ('{}', 0, False),
    ('{"gas_info":{"gas_used":"92393"}}', 1, False)])
def test_owner_preparation_uses_structured_key_free_simulation(simulation, rc, ok):
    calls = []
    draft = json.dumps({"body": {"messages": [{"@type": owner_tx.TYPES["create-miner"], "creator": "owner"}]},
                        "signatures": []})

    def run(cmd, stdin=""):
        calls.append((cmd, stdin))
        if cmd[:3] == ["dendrad", "tx", "simulate"]:
            assert cmd[3] == "-" and stdin == draft
            assert "--dry-run" in cmd and cmd[cmd.index("--output") + 1] == "json"
            assert cmd[cmd.index("--from") + 1] == "owner"
            return rc, simulation, "gas estimate: 999\n"
        if cmd[:3] == ["dendrad", "tx", "jobs"]:
            assert "--generate-only" in cmd and "--gas" in cmd and "--yes" not in cmd
            return 0, draft, ""
        return 0, '{"account":{"address":"owner"}}', ""

    result = owner_tx.prepare("create-miner", ["miner", "operator", "eu", "1", "pub"], "owner", "bench", run=run)
    assert result["ok"] is ok
    if ok:
        assert result["gas"] == (147829 if '"92393"' in simulation else 1)
    else:
        assert len(calls) == 2

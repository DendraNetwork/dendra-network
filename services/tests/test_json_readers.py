"""Chain fields need a readable record; diagnostics cannot stand in for one."""
import itertools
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
import client as dc
import cli
import faucet as fd
import final_season_facts as facts
import judge_worker as jw
import miner as md
from modea import keyring as kr
from modea import owner_tx

HASH = "AB" * 32


def proc(body, rc=0, err=""):
    return SimpleNamespace(returncode=rc, stdout=body, stderr=err)


def tx(**fields):
    return json.dumps({"txhash": HASH, "height": "9", **fields})


def test_faucet_known_inclusion(monkeypatch):
    calls = []
    monkeypatch.setattr(fd, "_run", lambda cmd: calls.append(cmd) or proc(tx()))
    assert fd._wait_tx(HASH.lower(), tries=1) == (True, "")
    assert calls[0][:4] == ["dendrad", "query", "tx", HASH.lower()]
    assert calls[0][4:6] == ["--output", "json"]


def test_faucet_known_refusal(monkeypatch):
    monkeypatch.setattr(fd, "_run", lambda cmd: proc(tx(code=5)))
    ok, why = fd._wait_tx(HASH, tries=1)
    assert ok is False and isinstance(why, fd.Unpaid) and "code 5" in why


@pytest.mark.parametrize("answer", ["", "bad", "{}", "[]", '{"height":"9"}',
    tx(txhash="CD" * 32), tx(height="0"), tx(height=None), tx(height=True),
    json.dumps({"txhash": HASH}), tx(code=True), tx(code=-1), tx(code=None),
    "Error: " + tx(), tx() + "\ntrailing error"])
def test_faucet_unknown_does_not_count_as_included(monkeypatch, answer):
    calls = []
    monkeypatch.setattr(fd, "_run", lambda cmd: calls.append(cmd) or proc(answer))
    monkeypatch.setattr(fd.time, "sleep", lambda _: None)
    ok, why = fd._wait_tx(HASH, tries=2)
    assert ok is False and why == "tx not included" and not isinstance(why, fd.Unpaid)
    assert len(calls) == 2


def test_faucet_failed_command_cannot_confirm(monkeypatch):
    monkeypatch.setattr(fd, "_run", lambda cmd: proc(tx(), rc=1))
    monkeypatch.setattr(fd.time, "sleep", lambda _: None)
    assert fd._wait_tx(HASH, tries=1) == (False, "tx not included")


@pytest.mark.parametrize("field", ["result_commit", "resultCommit"])
def test_commit_known_anchored(field):
    assert dc._commit_anchored(json.dumps({"commit": {field: "root"}})) is True


@pytest.mark.parametrize("record", [None, {}, {"result_commit": ""}, {"resultCommit": ""}])
def test_commit_known_absence(record):
    assert dc._commit_anchored(json.dumps({"commit": record})) is False


@pytest.mark.parametrize("answer", ["", "{}", "bad resultCommit", "[]",
    '{"message":"resultCommit unavailable"}', '{"commit":"result_commit"}',
    '{"commit":{"resultCommit":null}}', 'Error: {"commit":{"resultCommit":"root"}}'])
def test_commit_unknown_is_not_anchored_or_absent(answer):
    assert dc._commit_anchored(answer) is None


def test_commit_notfound_is_known_absence(monkeypatch):
    monkeypatch.setattr(dc.subprocess, "run", lambda *a, **kw: proc(
        "", rc=1, err="Error: rpc error: code = NotFound desc = not found"))
    assert dc._commit_anchored(dc.query("get-commit", "job__miner", flags=("--output", "json"))) is False


@pytest.mark.parametrize("initial", ["", "{}", '{"commit":null}', "timeout"])
def test_settlement_keeps_polling_unknown_and_absent(monkeypatch, initial):
    clock = [0]
    reads, settled = [], []
    monkeypatch.setattr(dc, "_verification_mode", lambda: 1)
    monkeypatch.setattr(dc.time, "time", lambda: clock[0])
    monkeypatch.setattr(dc.time, "sleep", lambda n: clock.__setitem__(0, clock[0] + n))

    def query(sub, key, flags=()):
        reads.append((sub, key, flags))
        if len(reads) == 1:
            if initial == "timeout":
                raise subprocess.TimeoutExpired("dendrad", 1)
            return initial
        return '{"commit":{"resultCommit":"root"}}'

    monkeypatch.setattr(dc, "query", query)
    monkeypatch.setattr(dc, "settle", lambda *a, **kw: settled.append(len(reads)) or {"settled": True})
    assert dc.settle_when_ready("job", 10, ["miner"], commit_wait=10) == {"settled": True}
    assert settled == [2]
    assert reads == [("get-commit", "job__miner", ("--output", "json"))] * 2


@pytest.mark.parametrize("wrapper", [lambda s: "Error: " + s, lambda s: s + "\nerror"])
def test_miner_registry_parses_whole_json(monkeypatch, wrapper):
    body = '{"miner":{"operator":"dendra1abc","stake":"7"}}'
    monkeypatch.setattr(md, "query", lambda *a, **kw: body)
    assert md.registry_record("miner") == (md.PRESENT, {"creator": "", "operator": "dendra1abc",
        "region": "", "stake": 7, "enc_pubkey": "", "vrf_pubkey": ""})
    monkeypatch.setattr(md, "query", lambda *a, **kw: wrapper(body))
    assert md.registry_record("miner")[0] == md.UNREAD


@pytest.mark.parametrize("rc,error,want", [
    (1, "Error: rpc error: code = NotFound desc = not found", md.ABSENT),
    (1, "Error: rpc error: code = Unavailable desc = code = NotFound", "raises"),
    (2, "Error: rpc error: code = NotFound desc = not found", "raises"),
    (0, "", md.UNREAD),
])
def test_miner_notfound_uses_cli_exit_and_grpc_error(monkeypatch, rc, error, want):
    monkeypatch.setattr(md.subprocess, "run", lambda *a, **kw: proc("{}", rc, error))
    if want == "raises":
        with pytest.raises(subprocess.CalledProcessError):
            md.registry_record("miner")
    else:
        assert md.registry_record("miner")[0] == want


def test_miner_notfound_in_diagnostic_is_unknown(monkeypatch):
    monkeypatch.setattr(md, "query", lambda *a, **kw: "diagnostic mentions code = NotFound")
    assert md.registry_record("miner")[0] == md.UNREAD


def test_owner_account_parses_whole_json():
    body = '{"account":{"address":"dendra1abc"}}'
    assert owner_tx.account("dendra1abc", run=lambda _: (0, body, "warning")) == ("0", "0")
    for bad in ("Error: " + body, body + "\nError: unavailable"):
        with pytest.raises(owner_tx.OwnerTxError):
            owner_tx.account("dendra1abc", run=lambda _: (0, bad, ""))


@pytest.mark.parametrize("error", [
    "m1 is not a valid name or address: decoding bech32 failed: invalid bech32 string length 2",
    "Error: key not found",
])
def test_keyring_retains_dependency_absence_text(tmp_path, monkeypatch, error):
    ring = SimpleNamespace(directory=str(tmp_path), backend=kr.TEST, flags=lambda: [])
    monkeypatch.setattr(kr, "run", lambda *a, **kw: (1, "", error))
    assert kr.key_state(ring, "m1")[0] == kr.ABSENT
    directory = tmp_path / kr.DIRS[kr.TEST]
    directory.mkdir()
    (directory / "m1.info").write_text("record", encoding="utf-8", newline="\n")
    assert kr.key_state(ring, "m1")[0] == kr.UNREADABLE


def test_key_listing_parses_whole_stdout(tmp_path, monkeypatch):
    ring = SimpleNamespace(directory=str(tmp_path), backend=kr.TEST, flags=lambda: [])
    monkeypatch.setattr(kr, "run", lambda *a, **kw: (0, '[]', "warning"))
    assert kr.list_keys(ring) == []
    monkeypatch.setattr(kr, "run", lambda *a, **kw: (0, 'Error: []', ""))
    with pytest.raises(kr.KeyringUnreadable):
        kr.list_keys(ring)


def test_keyring_generic_failure_is_not_absence(tmp_path, monkeypatch):
    ring = SimpleNamespace(directory=str(tmp_path), backend=kr.TEST, flags=lambda: [])
    monkeypatch.setattr(kr, "run", lambda *a, **kw: (1, "", "Error: input/output error"))
    assert kr.key_state(ring, "m1")[0] == kr.UNREADABLE
    monkeypatch.setattr(kr, "run", lambda *a, **kw: (0, "", "Error: key not found"))
    assert kr.key_state(ring, "m1")[0] == kr.UNREADABLE


def test_recovery_output_requires_whole_json(tmp_path):
    body = json.dumps({"mnemonic": " ".join(["word"] * 24)})
    for bad in ("some warning on stderr\n" + body, body + "\nerror", "[]"):
        assert md.keep_recovery_phrase(str(tmp_path), bad) is False
        assert not (tmp_path / md.RECOVERY_FILE).exists()


def test_node_status_requires_whole_json(monkeypatch):
    body = '{"sync_info":{"latest_block_height":"19"}}'
    monkeypatch.setattr(md, "run", lambda *a: body)
    assert md._chain_height() == 19
    for bad in ("Error: " + body, body + "\nerror"):
        monkeypatch.setattr(md, "run", lambda *a: bad)
        assert md._chain_height() is None


@pytest.mark.parametrize("at_block", [False, True])
def test_verdict_replay_reads_reason_field(at_block):
    accepted = '{"txhash": "ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB"}'
    refusal = '{"code": 18, "raw_log": "failed to execute message; message index: 0: index already set: invalid request", "txhash": "ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB"}'
    assert jw.verdict_post_outcome(accepted if at_block else refusal,
        include=lambda _: refusal)[0] == "already-set"
    unrelated = '{"code": 18, "events": [{"note": "- note: index already set"}], "raw_log": "different invalid request", "txhash": "ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB"}'
    assert jw.verdict_post_outcome(accepted if at_block else unrelated,
        include=lambda _: unrelated)[0] == "refused"


def test_sequence_retry_reads_json_reason(monkeypatch):
    calls = []
    monkeypatch.setattr(dc._cid, "chain_id", lambda *a: "bench")
    monkeypatch.setenv("DENDRA_MIN_GAS_PRICES", "0.0025udndr")   # a chain other than dendra-testnet needs a price
    monkeypatch.setattr(dc, "run", lambda cmd: calls.append(cmd) or tx(
        events=[{"note": "account sequence mismatch"}]))
    monkeypatch.setattr(dc.time, "sleep", lambda _: None)
    assert dc._tx_code(dc.tx_from("alice", "settle-semantic", "job")) == 0
    assert len(calls) == 1
    answers = iter([tx(code=32, raw_log="account sequence mismatch"), tx()])
    monkeypatch.setattr(dc, "run", lambda cmd: next(answers))
    assert dc._tx_code(dc.tx_from("alice", "settle-semantic", "job")) == 0


def test_faucet_hash_cannot_come_from_error_text():
    assert fd._txhash(tx()) == HASH
    assert fd._txhash("Error: txhash: " + HASH) is None
    assert fd._txhash('{"message":"txhash: ' + HASH + '"}') is None


@pytest.mark.parametrize("body,want", [
    ('{"commit":{"result_commit":"root"}}', True),
    ('{"commit":{"resultCommit":"root"}}', True),
    ('{"commit":{"result_commit":"root-extra"}}', False),
    ('{"commit":{"prompt_commit":"root"}}', False),
    ('{"message":"root"}', False),
    ('Error: root', False),
    ('{}', False),
])
def test_miner_matches_only_the_complete_commit_field(monkeypatch, body, want):
    calls = []
    monkeypatch.setattr(md, "query", lambda *a, **kw: calls.append((a, kw)) or body)
    assert md.commit_matches("job__miner", "root") is want
    assert calls == [(("get-commit", "job__miner"), {"flags": ("--output", "json")})]


@pytest.mark.parametrize("body,display", [
    ('{"commit":{"result_commit":"root"}}', "True"),
    ('{"commit":{}}', "False"),
    ('{"error":"resultCommit unavailable"}', "unknown"),
])
def test_job_cli_uses_commit_record(monkeypatch, capsys, body, display):
    monkeypatch.setattr(dc, "run", lambda *a: "open")
    monkeypatch.setattr(dc, "get_beacon", lambda *a: "seed")
    monkeypatch.setattr(dc, "registered_miners", lambda: [{"id": "miner"}])
    monkeypatch.setattr(dc, "committee", lambda *a: ["miner"])
    calls = []
    monkeypatch.setattr(dc, "query", lambda *a, **kw: calls.append(kw) or body)
    cli.cmd_job(SimpleNamespace(jid="job"))
    assert "commit anchored: " + display in capsys.readouterr().out
    assert calls == [{"flags": ("--output", "json")}]


def test_beacon_seed_is_read_from_record(monkeypatch):
    for seed in ("ab" * 32, "123:4"):
        calls = []
        monkeypatch.setattr(dc, "query", lambda *a, **kw: calls.append(kw) or json.dumps({"beacon": {"seed": seed}}))
        assert dc.get_beacon("job") == seed
        assert calls == [{"flags": ("--output", "json")}]
        for bad in (json.dumps({"error": "seed: " + seed}), "Error: seed: " + seed):
            monkeypatch.setattr(dc, "query", lambda *a, **kw: bad)
            assert dc.get_beacon("job") == ""


def test_operator_is_read_from_miner_record(monkeypatch):
    monkeypatch.setattr(md, "query", lambda *a, **kw: '{"miner":{"operator":"dendra1abc"}}')
    assert md.miner_operator("miner") == "dendra1abc"
    for bad in ('{"message":"operator: dendra1abc"}', "Error: operator: dendra1abc"):
        monkeypatch.setattr(md, "query", lambda *a, **kw: bad)
        assert md.miner_operator("miner") == ""


@pytest.mark.parametrize("state,positive,outcome", [
    ("open+paid+disputed+resolved+vindicated+quorum", True, "1"),
    ("open+paid+disputed+resolved+clawed+quorum", False, "0"),
    ("open+paid+disputed", False, None),
    ("", False, None),
    ("open+paid+disputed+unresolved", False, None),
    ("open+unpaid", False, None),
])
def test_season_outcomes_use_exact_markers(state, positive, outcome):
    job = {"state": state}
    assert facts.job_is_final_positive(job) is positive
    assert facts.audit_outcome(job) == outcome


def test_chain_marker_inventory_and_season_equivalence():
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
    rest = sorted(markers - {"open"})
    # Every chain-written state starts with open. Check every possible subset, including unreachable ones.
    for mask in itertools.product((False, True), repeat=len(rest)):
        state = "+".join(["open"] + [m for m, enabled in zip(rest, mask) if enabled])
        for slashed in (False, True):
            job = {"state": state, "slashed_primary": slashed}
            old_positive = ("+paid" in state and not any(m in state for m in facts._BAD_MARKERS)
                            and not slashed and not ("+disputed" in state and "resolved" not in state))
            old_outcome = (None if "+disputed" not in state or "resolved" not in state or "unwound" in state
                           else "0" if "clawed" in state or slashed else "1")
            assert facts.job_is_final_positive(job) is old_positive, job
            assert facts.audit_outcome(job) == old_outcome, job

"""Unknown reads must not authorize work, report zeros, or refund a possible payment."""
import importlib
import io
import json
import subprocess
import sys
import types
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import client as dc
import judge_worker as jw
import miner as md
import reveal_worker as rw
import gateway as gw
import faucet as fd
import capacity_sender as cs
import content_filter as cf


def proc(code=0, body="{}", err=""):
    return types.SimpleNamespace(returncode=code, stdout=body, stderr=err)


def fail(*args, **kwargs):
    raise subprocess.TimeoutExpired("read", 1)


@pytest.mark.parametrize("reader", ["out_json", "pools", "head"])
@pytest.mark.parametrize("failure", ["timeout", "status", "json"])
def test_client_unknown_is_not_empty(monkeypatch, reader, failure):
    monkeypatch.setattr(dc.subprocess, "run", fail if failure == "timeout" else
                        lambda *a, **k: proc(1 if failure == "status" else 0,
                                            "{}" if failure == "status" else "bad"))
    with pytest.raises((ValueError, RuntimeError, subprocess.SubprocessError)):
        dc.out_json(["read"]) if reader == "out_json" else getattr(dc, reader)()


@pytest.mark.parametrize("body", [{}, {"sync_info": {}}, {"sync_info": {"latest_block_height": "bad"}}])
def test_client_head_requires_a_height(monkeypatch, body):
    monkeypatch.setattr(dc.subprocess, "run", lambda *a, **k: proc(body=json.dumps(body)))
    with pytest.raises(ValueError):
        dc.head()


@pytest.mark.parametrize("body", [{"pools": []}, {"pools": {"treasury": True}},
                                   {"pools": {"treasury": "bad"}}])
def test_client_invalid_pools_are_unknown(monkeypatch, body):
    monkeypatch.setattr(dc.subprocess, "run", lambda *a, **k: proc(body=json.dumps(body)))
    with pytest.raises(ValueError):
        dc.pools()


def test_client_known_pool_zero_and_height_zero(monkeypatch):
    monkeypatch.setattr(dc.subprocess, "run", lambda *a, **k: proc())
    assert dc.pools() == {}
    monkeypatch.setattr(dc.subprocess, "run", lambda *a, **k: proc(
        body='{"sync_info":{"latest_block_height":"0"}}'))
    assert dc.head() == (0, None)


@pytest.mark.parametrize("module", [dc, jw, md, rw])
def test_successful_query_keeps_stderr_out_of_json(monkeypatch, module):
    monkeypatch.setattr(module.subprocess, "run", lambda *a, **k: proc(0, "{}", "warning"))
    assert json.loads(module.run(["dendrad", "query", "jobs", "params"])) == {}


@pytest.mark.parametrize("module", [dc, md])
def test_commit_polling_keeps_known_absence(monkeypatch, module):
    monkeypatch.setattr(module.subprocess, "run", lambda *a, **k: proc(
        1, '{"commit":{"result_commit":"ignore"}}', "rpc error: code = NotFound desc = missing"))
    assert "ignore" not in module.query("get-commit", "key")


@pytest.mark.parametrize("mode", [None, {"verification_mode": "bad"}, {"verification_mode": 2},
                                   {"verification_mode": True}])
def test_mode_unknown_stops_committee_selection(monkeypatch, mode):
    monkeypatch.setattr(dc, "jobs_params", lambda: mode)
    with pytest.raises(ValueError):
        dc._submit_committee_k()


def test_mode_known_zero_and_one(monkeypatch):
    monkeypatch.setattr(dc, "jobs_params", lambda: {})
    assert dc._submit_committee_k() == dc.COMMITTEE_K
    monkeypatch.setattr(dc, "jobs_params", lambda: {"verificationMode": "1"})
    assert dc._submit_committee_k() == 1


def test_client_failed_tx_query_cannot_confirm(monkeypatch):
    body = json.dumps({"txhash": "a" * 64, "height": "3"})
    monkeypatch.setattr(dc.subprocess, "run", lambda *a, **k: proc(1, body))
    monkeypatch.setattr(dc.time, "sleep", lambda *a: None)
    try:
        ok, _ = dc.wait_tx_reason(body, timeout=1)
    except subprocess.CalledProcessError:
        return
    assert not ok


@pytest.mark.parametrize("reader", ["anchored_root", "anchored_commit_fields"])
def test_judge_rejects_failed_commit_query(monkeypatch, reader):
    monkeypatch.setattr(jw.subprocess, "run", lambda *a, **k: proc(
        1, '{"commit":{"result_commit":"abc","prompt_commit":"def"}}'))
    with pytest.raises((ValueError, subprocess.CalledProcessError)):
        getattr(jw, reader)("key")


@pytest.mark.parametrize("body", ["bad", "", "{}", "[]", '{"commit":null}'])
def test_judge_unread_marker_cannot_be_absence(monkeypatch, body):
    monkeypatch.setattr(jw.subprocess, "run", lambda *a, **k: proc(body=body))
    state, why = jw.marker_state("job", "primary", 100, get_commit=jw.anchored_root,
                                 get_list=lambda *a: None)
    assert state is None
    vote, _ = jw.noreveal_verdict("job", "primary", marker=state, others_ok=0,
                                 others_missing=2, my_missing_for_primary=1)
    assert vote == "abstention"
    with pytest.raises(ValueError):
        jw.anchored_commit_fields("key")


@pytest.mark.parametrize("code,status", [(1, "NotFound"), (2, "NotFound"), (1, "Unavailable")])
def test_judge_only_notfound_is_known_absence(monkeypatch, code, status):
    monkeypatch.setattr(jw.subprocess, "run", lambda *a, **k: proc(
        code, '{"commit":{"result_commit":"ignore"}}', f"rpc error: code = {status} desc = missing"))
    if (code, status) == (1, "NotFound"):
        assert jw.anchored_root("key") == ""
        assert jw.anchored_commit_fields("key") == {}
    else:
        with pytest.raises(subprocess.CalledProcessError):
            jw.anchored_root("key")


@pytest.mark.parametrize("field", ["result", "resultCommit", "result_commit", "value"])
def test_judge_preserves_read_commit_fields(monkeypatch, field):
    monkeypatch.setattr(jw.subprocess, "run", lambda *a, **k: proc(body=json.dumps(
        {"commit": {field: "root", "promptCommit": "prompt"}})))
    assert jw.anchored_root("key") == "root"
    assert jw.anchored_commit_fields("key") == {"result": "root", "prompt": "prompt"}


def test_miner_failed_balance_is_unknown(monkeypatch):
    monkeypatch.setattr(md.subprocess, "run", lambda *a, **k: proc(
        1, '{"balances":[{"denom":"udndr","amount":"9"}]}'))
    assert md.bal_token("address") is None


@pytest.mark.parametrize("code,body", [(1, '{"sync_info":{"latest_block_height":"17"}}'),
                                       (0, 'diagnostic latest_block_height=19'),
                                       (0, '{"sync_info":{"latest_block_height":true}}'),
                                       (0, '{"sync_info":{"latest_block_height":-1}}')])
def test_reveal_failed_or_diagnostic_height_is_unknown(monkeypatch, code, body):
    monkeypatch.setattr(rw.subprocess, "run", lambda *a, **k: proc(code, body))
    assert rw.current_height() is None


J_OK = '{"height":"3","work":[],"judge":{"model":{"id":"chain-model"},"total_size_bytes":"9"}}'


@pytest.mark.parametrize("body", ["bad", "[]", "", "null", '{"judge":[]}', '{"judge":"x"}', '{"judge":{}}',
                                  '{"judge":{"model":null}}', '{"judge":{"model":"x"}}'])
def test_judge_model_unknown_stops_startup(monkeypatch, body):
    monkeypatch.setenv("DENDRA_JUDGE_MODEL_ID", "local-model")
    monkeypatch.setattr(jw.subprocess, "run", lambda *a, **k: proc(body=body))
    with pytest.raises(ValueError):
        jw.resolve_judge_model()
    assert jw.resolve_judge_model("manual") == ("manual", "cli")


@pytest.mark.parametrize("model_id", [7, None, ["m"], {"a": 1}, True])
def test_judge_model_id_that_is_not_a_string_stops_startup(monkeypatch, model_id):
    # A judge in force whose id is not a string is a malformed answer, never an absence that falls through to the
    # environment.
    monkeypatch.setenv("DENDRA_JUDGE_MODEL_ID", "local-model")
    body = json.dumps({"judge": {"model": {"id": model_id}}})
    monkeypatch.setattr(jw.subprocess, "run", lambda *a, **k: proc(body=body))
    with pytest.raises(ValueError):
        jw.resolve_judge_model()


def test_judge_model_is_read_from_current_models(monkeypatch):
    seen = []

    def fake(cmd, *a, **k):
        seen.append(list(cmd))
        return proc(body=J_OK)
    monkeypatch.setattr(jw.subprocess, "run", fake)
    assert jw.resolve_judge_model() == ("chain-model", "chain")
    assert seen and seen[0][:5] == ["dendrad", "query", "modelregistry", "current-models", "0"], seen


def test_judge_model_failed_read_retries(monkeypatch):
    answers = iter([proc(1), proc(body=J_OK)])
    monkeypatch.setattr(jw.subprocess, "run", lambda *a, **k: next(answers))
    with pytest.raises(subprocess.CalledProcessError):
        jw.resolve_judge_model()
    assert jw.resolve_judge_model() == ("chain-model", "chain")


@pytest.mark.parametrize("body", ['{"height":"3","work":[]}', '{"height":"3","work":[],"judge":null}',
                                  '{"judge":{"model":{"id":"  "}}}'])
def test_judge_model_known_empty_allows_configured_policy(monkeypatch, body):
    # No judge in force (the key absent, or null) is a known absence: the environment, then the default.
    monkeypatch.setattr(jw.subprocess, "run", lambda *a, **k: proc(body=body))
    monkeypatch.setenv("DENDRA_JUDGE_MODEL_ID", "configured")
    assert jw.resolve_judge_model() == ("configured", "env")
    monkeypatch.delenv("DENDRA_JUDGE_MODEL_ID")
    assert jw.resolve_judge_model() == (jw.DEFAULT_JUDGE_MODEL, "default")


@pytest.mark.parametrize("dynamic", [False, True])
@pytest.mark.parametrize("outcome", ["exception", "none", "error", "no-answer", "success"])
def test_gateway_unknown_keeps_reservation(monkeypatch, tmp_path, dynamic, outcome):
    monkeypatch.setattr(gw, "FREE_TIER", True)
    monkeypatch.setattr(gw, "DYN_PRICING", dynamic)
    monkeypatch.setattr(gw, "OUT_ALLOW", 10)
    monkeypatch.setattr(gw, "FREE_TOK_IP", 30)
    monkeypatch.setattr(gw, "FREE_TOK_DAY", 100)
    monkeypatch.setattr(gw, "QUOTA_FILE", str(tmp_path / "quota.json"))
    monkeypatch.setattr(gw, "_QUOTA", {"day": gw.datetime.date.today().isoformat(), "glob": 0,
                                        "ip": {}, "open": {}})
    calls = []

    def quick(*a, **k):
        calls.append("escrow possible")
        if outcome == "exception":
            raise TimeoutError("confirmation lost")
        return {"none": None, "error": {"error": "committee unread"},
                "no-answer": {"jid": "job", "answer": None},
                "success": {"jid": "job", "answer": "done", "in_tok": 2, "out_tok": 3}}[outcome]

    monkeypatch.setattr(gw.dc, "quick", quick)
    monkeypatch.setattr(gw.dc, "quick_metered", quick)
    gw.run_dendra([], ip="client")
    expected = 5 if outcome == "success" else 12
    assert gw._QUOTA["glob"] == expected
    assert gw._QUOTA["ip"]["client"] == expected
    saved = json.loads((tmp_path / "quota.json").read_text())
    assert saved == gw._QUOTA
    assert saved["open"] == ({"client": 12} if not dynamic and outcome != "success" else {})
    if outcome != "success":
        gw.run_dendra([], ip="client")
        gw.run_dendra([], ip="client")
        assert len(calls) == 2


@pytest.mark.parametrize("outcome", ["broadcast-timeout", "wait-timeout", "not-included", "no-hash",
                                      "failed-command", "missing-binary", "rejected", "success", "empty-inclusion"])
def test_faucet_cooldown_survives_unknown_payment(monkeypatch, tmp_path, outcome):
    monkeypatch.setattr(fd, "STATE_FILE", str(tmp_path / "state.json"))
    monkeypatch.setattr(fd, "_addr_last", {})
    monkeypatch.setattr(fd, "_ip_hits", {})
    monkeypatch.setattr(fd, "_global_hits", [])
    monkeypatch.setattr(fd, "_chain_id", lambda: "bench")
    monkeypatch.setattr(fd, "_pow_ok", lambda *a: True)
    monkeypatch.setattr(fd, "kit_floor_now", lambda: None)
    monkeypatch.setattr(fd, "drip_amount", lambda: (1, "setting"))
    monkeypatch.setattr(fd, "_log_detail", lambda *a: None)
    monkeypatch.setattr(fd.time, "sleep", lambda *a: None)

    def command(cmd, **kwargs):
        if cmd[1] == "tx":
            if outcome == "broadcast-timeout":
                return fail()
            if outcome == "missing-binary":
                raise FileNotFoundError("executable absent")
            return proc(1 if outcome == "failed-command" else 0,
                        "{}" if outcome == "no-hash" else '{"txhash":"' + "a" * 64 + '"}')
        if outcome == "wait-timeout":
            return fail()
        if outcome == "not-included":
            return proc(1, "", "unavailable")
        if outcome == "empty-inclusion":
            return proc(body="{}")
        return proc(body=json.dumps({"txhash": "a" * 64, "height": "1",
                                     "code": 5 if outcome == "rejected" else 0}))

    monkeypatch.setattr(fd, "_run", command)
    addr = "dendra1" + "a" * 38
    body = json.dumps({"address": addr}).encode()
    handler = object.__new__(fd.H)
    handler.headers = {"Content-Length": str(len(body))}
    handler.rfile = io.BytesIO(body)
    handler.client_address = ("127.0.0.1", 1)
    replies = []
    handler._send = lambda *a: replies.append(a)
    handler.do_POST()
    assert replies[0][0] == (200 if outcome == "success" else 502)
    refunded = outcome in ("missing-binary", "rejected")
    assert (addr not in fd._addr_last) == refunded
    assert len(fd._ip_hits[fd.client_key("127.0.0.1")]) == len(fd._global_hits) == 1
    fd._addr_last.clear()
    fd._ip_hits.clear()
    fd._global_hits.clear()
    fd._load_state()
    assert (addr not in fd._addr_last) == refunded


@pytest.mark.parametrize("failure", ["missing", "directory", "decode"])
def test_configured_blocklist_must_load_completely(monkeypatch, tmp_path, failure):
    path = tmp_path / "list"
    if failure == "directory":
        path.mkdir()
    elif failure == "decode":
        path.write_bytes(b"category\tpattern\n" * 10000 + b"\xff")
    monkeypatch.setenv("DENDRA_BLOCKLIST_FILE", str(path))
    with pytest.raises((OSError, UnicodeError)):
        cf._load_blocklist_file()


def test_unconfigured_and_read_empty_blocklists_are_known_empty(monkeypatch, tmp_path):
    monkeypatch.delenv("DENDRA_BLOCKLIST_FILE", raising=False)
    assert cf._load_blocklist_file() == []
    path = tmp_path / "list"
    path.write_text("", encoding="utf-8")
    monkeypatch.setenv("DENDRA_BLOCKLIST_FILE", str(path))
    assert cf._load_blocklist_file() == []


class Gauge:
    def __init__(self, *a, **k):
        self.value = None

    def set(self, value):
        self.value = value

    def labels(self, **k):
        return self

    def clear(self):
        pass


@pytest.fixture
def exporter(monkeypatch):
    fake = types.ModuleType("prometheus_client")
    fake.Gauge, fake.start_http_server = Gauge, lambda *a, **k: None
    monkeypatch.setitem(sys.modules, "prometheus_client", fake)
    monkeypatch.delitem(sys.modules, "exporter", raising=False)
    mod = importlib.import_module("exporter")
    yield mod
    monkeypatch.delitem(sys.modules, "exporter", raising=False)


def test_exporter_partial_exclusion_does_not_replace_complete(exporter, monkeypatch):
    ex = exporter
    monkeypatch.setenv("DENDRA_R2_EXCLUDE_KEYS", "first,second")
    monkeypatch.setenv("DENDRA_R2_EXCLUDE_ADDRS", "")
    healthy = False

    def lookup(cmd, **k):
        return proc(1 if cmd[3] == "second" and not healthy else 0, "dendra1" + cmd[3])

    monkeypatch.setattr(ex.subprocess, "run", lookup)
    with pytest.raises(ValueError):
        ex._resolve_excluded()
    monkeypatch.setattr(ex, "_R2_EXCLUDED", {"dendra1old", "dendra1complete"})
    monkeypatch.setattr(ex, "_R2_NEXT", 0)
    monkeypatch.setattr(ex, "_R2_EXCL_NEXT", 0)
    monkeypatch.setattr(ex.dc, "network_state", lambda: {"miners": [], "height": 1, "pools": {}})
    monkeypatch.setattr(ex.dc, "balance", lambda *a: 1)
    monkeypatch.setattr(ex.dc, "committee_seed_health", lambda: None)
    monkeypatch.setattr(ex.dc, "list_jobs_full", lambda: [])
    monkeypatch.setattr(ex, "_refresh_launch", lambda *a: None)
    ex.refresh()
    assert ex._R2_EXCLUDED == {"dendra1old", "dendra1complete"}
    assert ex.g_r2_conf.value == 1
    assert ex.g_r2.value is None
    healthy = True
    ex._R2_NEXT = 0
    ex.refresh()
    assert ex._R2_EXCLUDED == {"dendra1first", "dendra1second"}
    assert ex.g_r2_conf.value == 0


@pytest.mark.parametrize("failure", ["status", "timeout", "size"])
def test_vrf_unknown_stops_before_registration(monkeypatch, tmp_path, failure):
    monkeypatch.setattr(md, "_keyring", lambda: types.SimpleNamespace(seal_with="", open_with=""))
    monkeypatch.setattr(md, "_vrf_bin", lambda: "bench-vrf")
    monkeypatch.setattr(md.subprocess, "run", fail if failure == "timeout" else lambda *a, **k:
                        proc(1 if failure == "status" else 0, "bad" if failure == "size" else
                             "a" * 128 + " " + "b" * 64))
    with pytest.raises(RuntimeError):
        md.vrf_identity(tmp_path, "miner")
    assert not (tmp_path / "miner.vrf").exists()


@pytest.mark.parametrize("reader", ["judge_role", "judge_memory", "registration"])
def test_capacity_failed_read_is_unknown(reader):
    def run(*a):
        return 1, ('DENDRA_JUDGE_ROLE active\nDENDRA_JUDGE_MODE resident\n'
                   'DENDRA_JUDGE_MEMORY_ABSTENTIONS 0\n' if reader != "registration" else
                   '{"miner":{"operator":"address"}}'), "failure"
    result = cs.registration("miner", "key", "", run, lambda *a: "address") if reader == "registration" else \
        getattr(cs, reader)(run)
    assert result[0] == (cs.UNREAD if reader == "registration" else "unknown")
    if reader == "judge_memory":
        assert result[1] is None


@pytest.mark.parametrize("code,err,expected", [(1, "rpc error: code = NotFound", cs.ABSENT),
                                               (2, "rpc error: code = NotFound", cs.UNREAD),
                                               (1, "rpc error: code = Unavailable", cs.UNREAD)])
def test_capacity_registration_known_absence(code, err, expected):
    assert cs.registration("miner", "key", "", lambda *a: (code, "{}", err),
                           lambda *a: "address")[0] == expected

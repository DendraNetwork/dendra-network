# -*- coding: utf-8 -*-
"""The faucet and the gateway count per client address, and no address reaches their disk or the refusal log.

Their counters survive a restart, so they sit in a volume, and the volume is copied. The shipped handlers are driven. The subject
can be pointed at a copy (DENDRA_MODEA), so a harness can show each case turns red.
"""
import http.client
import importlib
import importlib.util
import io
import json
import os
import subprocess
import sys
import threading
import types
from pathlib import Path

import pytest

MODEA = os.environ.get("DENDRA_MODEA") or str(Path(__file__).resolve().parent.parent)
sys.path.insert(0, MODEA)

ADDRESS = "203.0.113.77"


def _load(name):
    spec = importlib.util.spec_from_file_location("bench_" + name, os.path.join(MODEA, name + ".py"))
    mod = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = mod
    spec.loader.exec_module(mod)
    return mod


def _key_module():
    return _load("modea/client_key")


def _run_python(code, env):
    return subprocess.run([sys.executable, "-c", code], cwd=MODEA, env=dict(os.environ, **env), capture_output=True, text=True, timeout=30)


# --- the key


def test_a_key_is_stable_and_never_holds_the_address():
    k = _key_module()
    assert k.client_key(ADDRESS) == k.client_key(ADDRESS)
    assert ADDRESS not in k.client_key(ADDRESS)
    assert k.client_key(ADDRESS) != k.client_key("203.0.113.78")


def test_a_key_reads_as_itself():
    k = _key_module()
    key = k.client_key(ADDRESS)
    assert k.client_key(key) == key
    assert k.stored_key(key) == key


def test_a_stored_gateway_key_keeps_its_account():
    k = _key_module()
    out = k.stored_key("acct:abc|" + ADDRESS)
    assert out == "acct:abc|" + k.client_key(ADDRESS)
    assert k.stored_key(out) == out


def test_the_key_depends_on_the_salt(monkeypatch):
    k = _key_module()
    before = k.client_key(ADDRESS)
    monkeypatch.setattr(k, "_SALT", b"x" * 32)
    assert k.client_key(ADDRESS) != before


CODE = "from modea import client_key as k; print(k.client_key('%s'))" % ADDRESS


def test_a_salt_file_gives_the_same_key_after_a_restart(tmp_path):
    salt = tmp_path / "salt"
    salt.write_bytes(b"s" * 32)
    env = {"DENDRA_IP_SALT_FILE": str(salt)}
    a, b = _run_python(CODE, env), _run_python(CODE, env)
    assert a.returncode == 0 and a.stdout == b.stdout


def test_without_a_salt_file_a_restart_draws_another_key():
    env = {"DENDRA_IP_SALT_FILE": ""}
    a, b = _run_python(CODE, env), _run_python(CODE, env)
    assert a.returncode == 0 and b.returncode == 0 and a.stdout != b.stdout


@pytest.mark.parametrize("content", [None, b"", b"short"])
def test_a_salt_file_that_cannot_serve_stops_the_service(tmp_path, content):
    salt = tmp_path / "salt"
    if content is not None:
        salt.write_bytes(content)
    p = _run_python(CODE, {"DENDRA_IP_SALT_FILE": str(salt)})
    assert p.returncode != 0
    assert ADDRESS not in p.stdout


# --- the faucet


@pytest.fixture
def faucet(monkeypatch, tmp_path):
    monkeypatch.setenv("DENDRA_FAUCET_POW_BITS", "0")
    while MODEA in sys.path:
        sys.path.remove(MODEA)
    sys.path.insert(0, MODEA)
    import faucet as F
    importlib.reload(F)
    monkeypatch.setattr(F, "STATE_FILE", str(tmp_path / "state.json"))
    monkeypatch.setattr(F, "POW_BITS", 0)
    monkeypatch.setattr(F, "IP_DAILY", 2)
    monkeypatch.setattr(F, "_chain_id", lambda: "bench-1")

    def run(cmd, t=60):
        if cmd[:4] == ["dendrad", "query", "jobs", "params"]:
            return types.SimpleNamespace(returncode=0, stdout=json.dumps({"params": {"min_stake": "1000000"}}), stderr="")
        if cmd[:4] == ["dendrad", "tx", "bank", "send"]:
            return types.SimpleNamespace(returncode=0, stdout=json.dumps({"txhash": "AB" * 32}), stderr="")
        return types.SimpleNamespace(returncode=0, stdout=json.dumps({"height": "9", "txhash": "AB" * 32}), stderr="")

    monkeypatch.setattr(F, "_run", run)
    F._ms_cache.update(value=None, at=0.0)
    F._addr_last.clear(), F._ip_hits.clear()
    del F._global_hits[:]
    yield F
    F._addr_last.clear(), F._ip_hits.clear()
    del F._global_hits[:]


class _Fake:
    def __init__(self, F, addr, ip):
        b = json.dumps({"address": addr}).encode()
        self.headers = {"Content-Length": str(len(b))}
        self.rfile = io.BytesIO(b)
        self.client_address = (ip, 0)
        self.out = []
        self.do_POST = types.MethodType(F.H.do_POST, self)

    def _send(self, code, obj):
        self.out.append((code, obj))


def _addr(n):
    # Addresses the faucet's own form check accepts, the same one drawn again and again.
    from modea import cosmos_addr
    return cosmos_addr.bech32_encode("dendra", cosmos_addr._convertbits(bytes([n]) * 20, 8, 5, True))


def _drip(F, n, ip=ADDRESS):
    h = _Fake(F, _addr(n), ip)
    h.do_POST()
    return h.out[0][0]


def test_the_faucets_file_holds_no_address(faucet, tmp_path):
    assert _drip(faucet, 1) == 200
    text = (tmp_path / "state.json").read_text("utf-8")
    assert ADDRESS not in text
    assert list(json.loads(text)["ip_hits"]) == [faucet.client_key(ADDRESS)]


def test_the_faucets_quota_still_counts_per_address(faucet):
    assert _drip(faucet, 1) == 200
    assert _drip(faucet, 2) == 200
    assert _drip(faucet, 3) == 429
    assert _drip(faucet, 4, ip="203.0.113.78") == 200


def test_the_faucets_quota_survives_a_restart_with_the_same_key(faucet):
    assert _drip(faucet, 1) == 200
    assert _drip(faucet, 2) == 200
    faucet._addr_last.clear(), faucet._ip_hits.clear()
    del faucet._global_hits[:]
    faucet._load_state()
    assert _drip(faucet, 3) == 429


def test_a_file_from_before_loses_its_addresses_at_the_first_load(faucet, tmp_path):
    now = faucet.time.time()
    (tmp_path / "state.json").write_text(json.dumps({"addr_last": {}, "ip_hits": {ADDRESS: [now, now]}, "global_hits": []}), "utf-8")
    faucet._load_state()
    assert ADDRESS not in faucet._ip_hits
    assert ADDRESS not in (tmp_path / "state.json").read_text("utf-8"), "not left for the next drip"
    assert _drip(faucet, 3) == 429, "the hits written before still count"


# --- the gateway


@pytest.fixture
def gateway(monkeypatch, tmp_path):
    monkeypatch.setenv("DENDRA_GW_HOST", "127.0.0.1")
    gw = _load("gateway")
    for name, value in {"API_KEY": "", "FREE_TIER": True, "DYN_PRICING": True, "OUT_ALLOW": 32, "PAID_OUT_ALLOW": 96, "EXPOSE_META": True,
                        "FREE_TOK_DAY": 10000, "FREE_TOK_IP": 10000, "QUOTA_FILE": str(tmp_path / "quota.json"), "TRUST_PROXY": True}.items():
        monkeypatch.setattr(gw, name, value)
    gw._QUOTA = {"day": gw.datetime.date.today().isoformat(), "glob": 0, "ip": {}, "open": {}}
    result = {"jid": "job", "answer": "An answer.", "in_tok": 4, "out_tok": 5, "truncated": False, "committee": ["miner"],
              "settle": {"settled": True}, "fee_actual": 590, "fee_escrow": 860}
    monkeypatch.setattr(gw.dc, "quick_metered", lambda *a, **k: dict(result))
    monkeypatch.setattr(gw.dc, "quick", lambda *a, **k: dict(result))
    server = gw.ThreadingHTTPServer(("127.0.0.1", 0), gw.Handler)
    thread = threading.Thread(target=lambda: server.serve_forever(poll_interval=0.01))
    thread.start()

    def request(body):
        conn = http.client.HTTPConnection("127.0.0.1", server.server_port, timeout=5)
        try:
            conn.request("POST", "/v1/chat/completions", body=json.dumps(body).encode(),
                         headers={"Content-Type": "application/json", "X-Forwarded-For": ADDRESS})
            r = conn.getresponse()
            r.read()
            return r.status
        finally:
            conn.close()

    yield types.SimpleNamespace(gw=gw, request=request, file=tmp_path / "quota.json")
    server.shutdown()
    thread.join()


MESSAGES = {"model": "dendra", "messages": [{"role": "user", "content": "hello"}]}


def test_the_gateways_file_holds_no_address(gateway):
    assert gateway.request(MESSAGES) == 200
    text = gateway.file.read_text("utf-8")
    assert ADDRESS not in text
    assert list(json.loads(text)["ip"]) == [gateway.gw.client_key(ADDRESS)]


def test_the_gateways_account_holds_no_address_with_a_key(gateway, monkeypatch):
    monkeypatch.setattr(gateway.gw, "API_KEY", "k")
    fake = types.SimpleNamespace(headers={"X-Forwarded-For": ADDRESS}, client_address=("127.0.0.1", 0))
    fake._client_ip = types.MethodType(gateway.gw.Handler._client_ip, fake)
    acct = gateway.gw.Handler._acct(fake)
    assert ADDRESS not in acct and acct.startswith("acct:") and acct.endswith(gateway.gw.client_key(ADDRESS))


def test_the_refusal_log_holds_no_address(gateway, monkeypatch, capfd):
    import content_filter as cf
    verdict = types.SimpleNamespace(category="c", stage="input", allowed=False)
    fake = types.SimpleNamespace(headers={"X-Forwarded-For": ADDRESS}, client_address=("127.0.0.1", 0))
    fake._client_ip = types.MethodType(gateway.gw.Handler._client_ip, fake)
    cf.log_refusal(gateway.gw.Handler._acct(fake), verdict, "prompt")
    assert ADDRESS not in capfd.readouterr().err


def test_a_quota_file_from_before_loses_its_addresses_at_the_first_load(gateway):
    gw = gateway.gw
    day = gw.datetime.date.today().isoformat()
    gateway.file.write_text(json.dumps({"day": day, "glob": 7, "ip": {ADDRESS: 7, "acct:abc|" + ADDRESS: 3}, "open": {}}), "utf-8")
    gw._quota_load()
    assert gw._QUOTA["ip"] == {gw.client_key(ADDRESS): 7, "acct:abc|" + gw.client_key(ADDRESS): 3}
    assert ADDRESS not in gateway.file.read_text("utf-8"), "not left for the next request"


def test_an_open_reservation_from_before_is_still_charged_to_its_address(gateway):
    gw = gateway.gw
    day = gw.datetime.date.today().isoformat()
    gateway.file.write_text(json.dumps({"day": day, "glob": 1, "ip": {}, "open": {ADDRESS: 5}}), "utf-8")
    gw._quota_load()
    assert gw._QUOTA["ip"][gw.client_key(ADDRESS)] == gw.FREE_TOK_IP

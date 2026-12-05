"""Loopback HTTP with the shipped handler and real signature verification."""
import base64
import hashlib
import http.client
import importlib.util
import json
import os
import sys
import threading
import time
from http.server import ThreadingHTTPServer
from pathlib import Path
from types import SimpleNamespace

import pytest

ROOT = Path(__file__).resolve().parents[3]
# The battery plays this file from a copy of prototype/ alone; DENDRA_REPO names the tree that carries dendra/.
REPO = Path(os.environ.get("DENDRA_REPO") or ROOT)
SOURCE = ROOT / "services/capacity_server.py"
COMPOSE = REPO / "dendra/ops/hote/mainnet-host/capacity/compose.yml"
sys.path.insert(0, str(SOURCE.parent))

from modea import cosmos_addr, relay_canon, relay_carrier, relay_signature as rs  # noqa: E402

MINER = cosmos_addr.bech32_encode("dm", cosmos_addr._convertbits(b"test-miner", 8, 5))
BODY = b'{"node_id":"fixture","model":"fixture-model"}'.ljust(8192)


@pytest.fixture
def mainnet(monkeypatch, tmp_path):
    for line in COMPOSE.read_text().splitlines():
        key, _, value = line.strip().partition(":")
        if key.startswith("DENDRA_"):
            monkeypatch.setenv(key, value.strip().strip('"'))
    monkeypatch.setenv("DENDRA_CAPACITY_DB", str(tmp_path / "capacity.json"))
    path = os.environ.get("DENDRA_CAPACITY_SERVER_FILE", SOURCE)
    spec = importlib.util.spec_from_file_location("capacity_mainnet_fixture", path)
    cs = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(cs)

    monkeypatch.setattr(cs, "_onchain_miner_ids", lambda: {MINER})
    chain = {"measured": True, "registered": 1, "present": 1}
    monkeypatch.setattr(cs, "onchain_block", lambda: cs.PresenceSnapshot(chain, frozenset([MINER]) if chain["present"] else frozenset()))
    server = ThreadingHTTPServer(("127.0.0.1", 0), cs.Handler)
    threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True).start()

    def request(method, path="/capacity", body=None, headers=None):
        connection = http.client.HTTPConnection(*server.server_address, timeout=5)
        try:
            connection.request(method, path, body, headers or {})
            response = connection.getresponse()
            return response.status, json.loads(response.read())
        finally:
            connection.close()

    try:
        yield cs, chain, request
    finally:
        server.shutdown()
        server.server_close()


def test_mainnet_rejects_unproven_reports_without_writing(mainnet):
    cs, _, request = mainnet
    assert request("POST", body=BODY + b" ", headers={rs.HEADER_SIG: "!!!"})[0] == 413
    for headers in ({rs.HEADER_SIG: "!!!"}, {}):
        assert request("POST", body=BODY, headers=headers)[0] == 403
        assert not cs.DB.exists()
        assert request("GET")[1]["models"] == {}


def test_mainnet_accepts_a_verified_operator_report(mainnet, monkeypatch):
    from cryptography.hazmat.primitives import hashes, serialization
    from cryptography.hazmat.primitives.asymmetric import ec, utils

    cs, _, request = mainnet
    key = ec.generate_private_key(ec.SECP256K1())
    pub = key.public_key().public_bytes(serialization.Encoding.X962, serialization.PublicFormat.CompressedPoint)
    operator = cosmos_addr.address_from_pubkey(pub, "dendra")
    message = relay_canon.canonical_message("capacity", MINER, BODY, MINER, 0)
    doc = relay_carrier.document_amino(hashlib.sha256(message).digest(), operator, "10", "1")
    r, s = utils.decode_dss_signature(key.sign(doc, ec.ECDSA(hashes.SHA256())))
    s = min(s, relay_carrier.SECP256K1_ORDER - s)
    signature = r.to_bytes(32, "big") + s.to_bytes(32, "big")
    headers = {
        rs.HEADER_MINER: MINER, rs.HEADER_HEIGHT: "0", rs.HEADER_ACCT: "10", rs.HEADER_SEQ: "1",
        rs.HEADER_PUBKEY: base64.b64encode(pub).decode(), rs.HEADER_SIG: base64.b64encode(signature).decode(),
    }
    # The newly appointed operator signs throughout. The registry initially names its predecessor.
    registered = ["previous operator"]
    now = [time.time()]
    def read_registry(cmd, **kwargs):
        assert cmd[:4] == ["dendrad", "query", "jobs", "list-miner"]
        if registered[0] is None:
            raise OSError("fixture node unavailable")
        return SimpleNamespace(returncode=0, stdout=json.dumps({
            "miner": [{"miner_id": MINER, "operator": registered[0]}], "pagination": {"next_key": None}}))

    monkeypatch.setattr(cs.subprocess, "run", read_registry)
    monkeypatch.setattr(cs.time, "time", lambda: now[0])
    assert request("POST", body=BODY, headers=headers)[0] == 403
    registered[0] = None
    now[0] += 48 * 3600
    assert request("POST", body=BODY, headers=headers)[0] == 503
    assert not cs.DB.exists()
    registered[0] = operator
    assert request("POST", body=BODY[:-1] + b"\t", headers=headers)[0] == 403
    assert not cs.DB.exists()
    assert request("POST", body=BODY, headers=headers) == (200, {"status": "ok", "proven": True})
    assert request("GET")[1]["models"] == {"fixture-model": 1}


def test_mainnet_ignores_preexisting_unsigned_reports(mainnet):
    cs, _, request = mainnet
    cs.DB.write_text(json.dumps({"old": dict(cs._clean({"node_id": "old", "model": "legacy"}), ts=time.time())}))
    before = cs.DB.read_bytes()
    code, view = request("GET")
    assert code == 200 and view["models"] == {} and view["nodes"] == []
    assert cs.DB.read_bytes() == before


def test_mainnet_health_attests_to_signed_ingest(mainnet):
    _, _, request = mainnet
    assert request("GET", "/health") == (200, {"status": "ok", "require_signed": True})


def test_present_miners_without_reports_are_unmeasured(mainnet):
    cs, chain, request = mainnet
    code, view = request("GET")
    assert code == 200 and view["onchain"]["present"] == 1
    assert view["present_hardware"] == {"measured": False}

    chain["present"] = 0
    code, view = request("GET")
    hardware = view["present_hardware"]
    assert code == 200 and view["onchain"]["present"] == 0 and hardware["measured"] is True
    assert all(hardware[key] == 0 for key in ("vram_total_mb", "ram_total_mb", "tflops_total", "cpu_cores_total",
                                               "judges_cpu_active"))

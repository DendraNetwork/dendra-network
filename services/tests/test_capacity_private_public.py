# -*- coding: utf-8 -*-
"""What leaves /capacity and what stays on its disk: decisions Q1 and Q2 of the owner.

A public row carries a family and rounded figures, `machines` is a rounded count of a private key, `gpu_nodes` leaves CPU
judges out, a row's id can be a salted hash, and the store can hold what a row says and nothing finer. Values planted in every
private field must then be absent from the document, the metrics, the log and, with the store reduced, the disk.

The shipped `_clean`, `aggregate`, `_reduced` and `Handler` are driven in-process. The subject can be pointed at a mutated copy
(DENDRA_CAPACITY_SERVER_FILE), so a harness can show each case turns red.
"""
import importlib.util
import json
import os
import subprocess
import sys
import threading
import time
import urllib.request
from http.server import ThreadingHTTPServer
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

import gpu_tflops  # noqa: E402

if os.environ.get("DENDRA_CAPACITY_SERVER_FILE"):
    _spec = importlib.util.spec_from_file_location("capacity_server", os.environ["DENDRA_CAPACITY_SERVER_FILE"])
    cs = importlib.util.module_from_spec(_spec)
    sys.modules["capacity_server"] = cs
    _spec.loader.exec_module(cs)
else:
    import capacity_server as cs  # noqa: E402

CHAIN = {"measured": True, "registered": 9, "present": 2, "window_start": 0, "height": 1, "avail_epoch_blocks": 100}
SEEN_NAME = "NVIDIA GeForce RTX 4090"
CANARIES = {"node": "m-CANARYNODEID", "machine": "CANARYMACHINEKEY", "miner": "dm1canaryminer", "vram": 24263, "ram": 64171}


def report(mid="dm1a", gpu=SEEN_NAME, machine="box-a", backend="gpu", proven=True, node=None, vram=24263, ram=64171, cores=17,
           age=0):
    rep = cs._clean({"node_id": node or "m-" + mid, "machine": machine, "backend": backend, "gpu": gpu, "gpu_count": 1,
                     "vram_mb": vram, "ram_mb": ram, "cpu_cores": cores, "tier": 3, "model": "mistral-nemo",
                     "can_judge": False, "judge_backend": "none", "miner_ids": [mid]})
    rep["_proven"] = mid if proven else ""
    rep["ts"] = time.time() - age
    return rep


def store_of(*reps):
    return {cs.storage_key(r): r for r in reps}


def fleet(n, **kw):
    return [report("dm1%03d" % i, machine="box-%03d" % i, **kw) for i in range(n)]


@pytest.fixture(autouse=True)
def registry(monkeypatch):
    monkeypatch.setattr(cs, "_onchain_miner_ids", lambda: {"dm1%03d" % i for i in range(40)} | {"dm1a", CANARIES["miner"]})
    monkeypatch.setattr(cs, "PRIVATE_ROWS", False)
    monkeypatch.setattr(cs, "REDUCED_STORE", False)


@pytest.mark.parametrize("count,want", [(0, 0), (1, None), (4, None), (5, 5), (9, 5), (10, 10), (41, 40)])
def test_machines_is_a_real_count_rounded_down_and_never_a_false_zero(count, want):
    doc = cs.aggregate(store_of(*fleet(count)), CHAIN)
    assert doc["machines"] == want
    assert doc["verified"]["machines"] == want
    assert doc["machines_step"] == 5


def test_two_identities_of_one_machine_are_one_machine():
    reps = [report("dm1%03d" % i, machine="box-%03d" % (i // 2)) for i in range(20)]
    doc = cs.aggregate(store_of(*reps), CHAIN)
    assert doc["live_nodes"] == 20
    assert doc["machines"] == 10
    assert doc["verified"]["machines"] == 10


def test_a_report_without_a_machine_key_is_one_machine_of_its_own():
    reps = [report("dm1%03d" % i, machine="") for i in range(5)]
    assert cs.aggregate(store_of(*reps), CHAIN)["machines"] == 5


def test_unsigned_posts_cannot_read_the_exact_count_by_moving_it_across_a_step():
    reps = fleet(13)
    base = cs.aggregate(store_of(*reps), CHAIN)["machines"]
    for extra in range(1, 8):
        probes = [report("x%d" % i, machine="probe-%d" % i, proven=False) for i in range(extra)]
        assert cs.aggregate(store_of(*(reps + probes)), CHAIN)["machines"] == base


def test_gpu_nodes_leaves_cpu_judges_out():
    reps = fleet(6) + [report("dm1%03d" % i, gpu="", backend="cpu", machine="cpu-%d" % i) for i in range(10, 13)]
    doc = cs.aggregate(store_of(*reps), CHAIN)
    assert doc["live_nodes"] == 9
    assert doc["gpu_nodes"] == doc["gpus"] == 6
    assert doc["verified"]["gpu_nodes"] == doc["verified"]["gpus"] == 6


def test_a_card_that_reports_no_name_still_counts_as_a_card():
    doc = cs.aggregate(store_of(report(gpu="", backend="gpu")), CHAIN)
    assert doc["gpu_nodes"] == 1


@pytest.mark.parametrize("name,family", [
    ("NVIDIA GeForce RTX 4090", "NVIDIA RTX 40 series"),
    ("NVIDIA GeForce RTX 4090 Laptop GPU", "NVIDIA RTX 40 series"),
    ("NVIDIA GeForce RTX 5060 Ti", "NVIDIA RTX 50 series"),
    ("NVIDIA GeForce RTX 3060 Ti", "NVIDIA RTX 30 series"),
    ("NVIDIA GeForce RTX 2080", "NVIDIA RTX 20 series"),
    ("NVIDIA GeForce GTX 1660 SUPER", "NVIDIA GTX 16 series"),
    ("NVIDIA GeForce GTX 1080", "NVIDIA GTX 10 series"),
    ("NVIDIA RTX 4000 Ada Generation", "NVIDIA professional"),
    ("NVIDIA RTX 5000 Ada Generation", "NVIDIA professional"),
    ("NVIDIA RTX A1000", "NVIDIA professional"),
    ("NVIDIA RTX A4000", "NVIDIA professional"),
    ("Quadro RTX 4000", "NVIDIA professional"),
    ("NVIDIA A100-SXM4-40GB", "NVIDIA datacenter"),
    ("NVIDIA H100 PCIe", "NVIDIA datacenter"),
    ("NVIDIA CMP 170HX", "NVIDIA CMP series"),
    ("CMP 170HX", "NVIDIA CMP series"),
    ("NVIDIA TITAN RTX", "NVIDIA"),
    ("AMD Radeon RX 7900 XTX", "AMD Radeon"),
    ("AMD Instinct MI300X", "AMD"),
    ("Apple M3 Max", "Apple silicon"),
    ("Intel Arc A770", "Intel"),
    ("", ""),
])
def test_family_of_a_card(name, family):
    assert cs._gpu_family(name) == family


@pytest.mark.parametrize("name", ["ACME-RIG-of-alice", "alice's rig", "NOT-A-CARD 4090", "<script>alert(1)</script>"])
def test_a_name_nobody_knows_is_never_repeated(name):
    fam = cs._gpu_family(name)
    assert fam == "other"
    row = cs.aggregate(store_of(report(gpu=name)), CHAIN)["nodes"][0]
    assert row["gpu"] == "other"


def test_a_family_reads_as_itself():
    for fam in cs._GPU_FAMILY_NAMES:
        assert cs._gpu_family(fam) == fam


def _families(doc):
    return sorted(r["gpu"] for r in doc["nodes"])


def test_a_family_below_the_floor_is_shown_under_its_vendor():
    reps = [report("dm1%03d" % i, gpu="AMD Radeon RX 7900 XTX", machine="r%d" % i) for i in range(4)]
    reps += [report("dm1%03d" % i, machine="n%d" % i) for i in range(10, 15)]
    doc = cs.aggregate(store_of(*reps), CHAIN)
    assert _families(doc) == ["AMD"] * 4 + ["NVIDIA RTX 40 series"] * 5


def test_at_the_floor_the_family_is_shown():
    reps = [report("dm1%03d" % i, gpu="AMD Radeon RX 7900 XTX", machine="r%d" % i) for i in range(5)]
    assert _families(cs.aggregate(store_of(*reps), CHAIN)) == ["AMD Radeon"] * 5


def test_declared_rows_do_not_make_a_family_common():
    reps = [report(machine="real")] + [report("x%d" % i, machine="x%d" % i, proven=False) for i in range(9)]
    doc = cs.aggregate(store_of(*reps), CHAIN)
    assert set(_families(doc)) == {"NVIDIA"}


def test_stale_rows_do_not_make_a_family_common():
    reps = [report("dm1%03d" % i, gpu="AMD Radeon RX 7900 XTX", machine="r%d" % i, age=(2 * cs.STALE_S if i else 0)) for i in range(5)]
    assert set(_families(cs.aggregate(store_of(*reps), CHAIN))) == {"AMD"}


def test_a_row_without_a_card_stays_without_a_family():
    doc = cs.aggregate(store_of(report(gpu="", backend="cpu")), CHAIN)
    assert doc["nodes"][0]["gpu"] == ""


def _doc_text(store):
    return json.dumps(cs.aggregate(store, CHAIN))


def test_off_a_row_keeps_the_id_the_report_chose():
    doc = cs.aggregate(store_of(report(node="m-chosen")), CHAIN)
    assert doc["nodes"][0]["node_id"] == "m-chosen"
    assert "salt" not in doc["_provenance"]["rows"]


def test_on_no_row_carries_the_id_the_report_chose(monkeypatch):
    monkeypatch.setattr(cs, "PRIVATE_ROWS", True)
    text = _doc_text(store_of(report(node="m-chosen"), report("dm1b", node="m-other", machine="b")))
    assert "m-chosen" not in text and "m-other" not in text
    assert "salt" in cs.aggregate({}, CHAIN)["_provenance"]["rows"]


def test_on_a_row_id_is_stable_in_a_process_and_differs_between_ids(monkeypatch):
    monkeypatch.setattr(cs, "PRIVATE_ROWS", True)
    r1, r2 = report("dm1a"), report("dm1b")
    a, b = cs._public_node_id(r1), cs._public_node_id(r2)
    assert a == cs._public_node_id(r1) and a != b
    assert len(a) == 18 and a.startswith("n-")


def test_on_the_salt_changes_the_id(monkeypatch):
    monkeypatch.setattr(cs, "PRIVATE_ROWS", True)
    r = report("dm1a")
    a = cs._public_node_id(r)
    monkeypatch.setattr(cs, "_ROW_SALT", b"another salt")
    assert cs._public_node_id(r) != a


def test_on_an_unsigned_post_of_the_right_id_does_not_show_the_hash_of_a_signed_row(monkeypatch):
    monkeypatch.setattr(cs, "PRIVATE_ROWS", True)
    signed = report("dm1a", node="m-3eb1bd4399", machine="box-a")
    guesses = [report("x%d" % i, node="m-3eb1bd43%02x" % i, machine="probe-%d" % i, proven=False) for i in range(256)]
    rows = cs.aggregate(store_of(signed, *guesses), CHAIN)["nodes"]
    ids = [r["node_id"] for r in rows]
    assert len(ids) == 257 and len(set(ids)) == 257
    assert cs._public_node_id(signed) in ids


def test_on_the_order_of_the_rows_does_not_follow_the_id_the_report_chose(monkeypatch):
    monkeypatch.setattr(cs, "PRIVATE_ROWS", True)
    reps = [report("dm1%03d" % i, machine="b%d" % i, node="m-%03d" % i) for i in range(20)]
    rows = cs.aggregate(store_of(*reps), CHAIN)["nodes"]
    assert [r["node_id"] for r in rows] == sorted(r["node_id"] for r in rows)
    assert [r["node_id"] for r in rows] != [cs._public_node_id(r) for r in reps]


def test_on_the_two_twins_still_fold(monkeypatch):
    monkeypatch.setattr(cs, "PRIVATE_ROWS", True)
    signed = report("dm1a", node="m-same", machine="same")
    declared = report("dm1a", node="m-same", machine="same", proven=False)
    doc = cs.aggregate(store_of(signed, declared), CHAIN)
    assert doc["declared_folded"] == 1 and len(doc["nodes"]) == 1


def test_no_private_value_leaves_the_document(monkeypatch):
    monkeypatch.setattr(cs, "PRIVATE_ROWS", True)
    reps = [report(CANARIES["miner"], node=CANARIES["node"], machine=CANARIES["machine"], gpu="NVIDIA GeForce RTX 4090",
                   vram=CANARIES["vram"], ram=CANARIES["ram"], cores=17)] + fleet(6)
    text = _doc_text(store_of(*reps))
    for needle in (CANARIES["node"], CANARIES["machine"], CANARIES["miner"], SEEN_NAME, "GeForce", str(CANARIES["vram"]),
                   str(CANARIES["ram"])):
        assert needle not in text


# --- the store, reduced


def test_a_reduced_record_holds_no_exact_figure_and_keeps_what_the_season_reads():
    rep = report(CANARIES["miner"], node=CANARIES["node"], machine=CANARIES["machine"], vram=24263, ram=64171, cores=17)
    rep.update(kit_version=31, judge_role="active", _signed_height=7, _signed_sequence=8)
    out = cs._reduced(rep)
    assert out["gpu"] == "NVIDIA RTX 40 series"
    assert (out["vram_mb"], out["ram_mb"], out["cpu_cores"]) == (24576, 65536, 16)
    assert "GeForce" not in json.dumps(out)
    assert not [k for k in out if "tflops" in k.lower()], "beside the family, a figure of TFLOPS names the model"
    for key in ("_proven", "kit_version", "judge_role", "ts", "machine", "node_id", "miner_ids", "_signed_height",
                "_signed_sequence", "host_share", "gpu_count"):
        assert out[key] == rep[key], key


def test_reducing_twice_changes_nothing():
    once = cs._reduced(report())
    assert cs._reduced(once) == once


def _present(reps):
    return frozenset(r["_proven"] for r in reps)


def test_a_reduced_store_gives_the_same_public_document_as_the_exact_one(monkeypatch):
    reps = fleet(7) + [report("dm1%03d" % i, gpu="", backend="cpu", machine="cpu-%d" % i, vram=0) for i in range(20, 23)]
    present = _present(reps)
    exact = store_of(*reps)
    a = cs.aggregate(exact, cs.PresenceSnapshot(CHAIN, present))
    assert a["present_hardware"]["measured"] is True and a["present_hardware"]["tflops_total"] > 0
    monkeypatch.setattr(cs, "REDUCED_STORE", True)
    cs._CARD_NAMES.clear()
    reduced = {}
    for k, v in exact.items():
        cs._keep_card_name(k, v)
        reduced[k] = cs._reduced(v)
    b = cs.aggregate(reduced, cs.PresenceSnapshot(CHAIN, present))
    for doc in (a, b):
        doc.pop("generated_at"), doc.pop("onchain")
    assert a == b
    cs._CARD_NAMES.clear()


@pytest.mark.parametrize("name,count", [("NVIDIA GeForce RTX 3060", 400), ("NVIDIA CMP 170HX", 100), ("NVIDIA GeForce RTX 2060", 200)])
def test_the_total_of_a_fleet_of_one_model_does_not_move_when_the_store_is_reduced(name, count, monkeypatch):
    reps = [report("m%04d" % i, gpu=name, machine="b%d" % i) for i in range(count)]
    present = _present(reps)
    exact = store_of(*reps)
    a = cs.present_hardware(exact, time.time(), CHAIN, present)["tflops_total"]
    monkeypatch.setattr(cs, "REDUCED_STORE", True)
    cs._CARD_NAMES.clear()
    reduced = {}
    for k, v in exact.items():
        cs._keep_card_name(k, v)
        reduced[k] = cs._reduced(v)
    assert cs.present_hardware(reduced, time.time(), CHAIN, present)["tflops_total"] == a > 0
    cs._CARD_NAMES.clear()


def test_after_a_restart_the_total_is_not_known_until_the_names_come_back(monkeypatch):
    reps = fleet(6)
    present = _present(reps)
    monkeypatch.setattr(cs, "REDUCED_STORE", True)
    cs._CARD_NAMES.clear()
    store = {k: cs._reduced(v) for k, v in store_of(*reps).items()}
    assert cs.present_hardware(store, time.time(), CHAIN, present)["tflops_total"] is None
    for k, v in store_of(*reps[:-1]).items():
        cs._keep_card_name(k, v)
    assert cs.present_hardware(store, time.time(), CHAIN, present)["tflops_total"] is None, "one card short is not a total"
    for k, v in store_of(*reps).items():
        cs._keep_card_name(k, v)
    assert cs.present_hardware(store, time.time(), CHAIN, present)["tflops_total"] is not None
    cs._CARD_NAMES.clear()


def test_a_card_outside_the_table_stays_outside_it_once_reduced(capsys, monkeypatch):
    name = "NVIDIA GeForce RTX 9999"
    assert gpu_tflops.tflops_of(name) is None
    reps = [report("dm1%03d" % i, gpu=name, machine="b%d" % i) for i in range(6)]
    present = _present(reps)
    monkeypatch.setattr(cs, "REDUCED_STORE", True)
    cs._CARD_NAMES.clear()
    store = {}
    for k, v in store_of(*reps).items():
        cs._keep_card_name(k, v)
        store[k] = cs._reduced(v)
    hardware = cs.present_hardware(store, time.time(), CHAIN, present)
    assert hardware["cards_not_in_table"] == 5 and hardware["tflops_total"] is None
    cs._CARD_NAMES.clear()


def test_the_season_reads_a_reduced_store_as_it_reads_the_exact_one(tmp_path, monkeypatch):
    import final_season_server as fss
    mid = "dm1qqqqqqqqqqqqqqqqqqrzjg8h"
    assert fss.MINER_ID.match(mid)
    rep = report(mid)
    rep.update(kit_version=31, judge_role="active", ts=int(time.time()))
    exact, reduced = tmp_path / "exact.json", tmp_path / "reduced.json"
    exact.write_text(json.dumps({cs.KEY_PROVEN + mid: rep}), "utf-8")
    reduced.write_text(json.dumps({cs.KEY_PROVEN + mid: cs._reduced(rep)}), "utf-8")
    read = fss.read_capacity_registry(str(reduced))
    assert read == fss.read_capacity_registry(str(exact))
    assert read[mid] == (31, "active", rep["ts"])


# --- the disk, the log and the routes, through the shipped handler


@pytest.fixture
def server(tmp_path, monkeypatch):
    db = tmp_path / "capacity.json"
    monkeypatch.setattr(cs, "DB", db)
    monkeypatch.setattr(cs, "onchain_block", lambda: CHAIN)
    monkeypatch.setattr(cs, "_proven_miner_of", lambda headers, raw: headers.get("X-Test-Proven") or "")
    monkeypatch.setattr(cs, "_signed_order", lambda headers: (1, 1))
    cs._RATE.clear(), cs._RATE_SIGNED.clear()
    cs._TFLOPS_UNKNOWN.clear()
    cs._CARD_NAMES.clear()
    srv = ThreadingHTTPServer(("127.0.0.1", 0), cs.Handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    yield srv, db
    srv.shutdown()


def _post(srv, body, proven=""):
    req = urllib.request.Request("http://127.0.0.1:%d/capacity" % srv.server_address[1], data=json.dumps(body).encode())
    if proven:
        req.add_header("X-Test-Proven", proven)
    with urllib.request.urlopen(req, timeout=10) as r:
        return r.status, json.loads(r.read())


def _get(srv, path):
    with urllib.request.urlopen("http://127.0.0.1:%d%s" % (srv.server_address[1], path), timeout=10) as r:
        return r.read().decode()


BODY = {"node_id": CANARIES["node"], "machine": CANARIES["machine"], "backend": "gpu", "gpu": "NVIDIA GeForce RTX 4090", "gpu_count": 1,
        "vram_mb": CANARIES["vram"], "ram_mb": CANARIES["ram"], "cpu_cores": 17, "tier": 3, "model": "mistral-nemo", "kit_version": 31,
        "judge_role": "active", "miner_ids": [CANARIES["miner"]]}


def test_a_deposit_says_whether_it_was_proven(server):
    srv, _ = server
    assert _post(srv, BODY)[1] == {"status": "ok", "proven": False}
    assert _post(srv, BODY, proven=CANARIES["miner"])[1] == {"status": "ok", "proven": True}


def test_the_log_of_a_deposit_holds_no_id_and_no_exact_figure(server, capsys):
    srv, _ = server
    _post(srv, BODY, proven=CANARIES["miner"])
    out = capsys.readouterr().out
    assert "report stored" in out
    for needle in (CANARIES["node"], CANARIES["machine"], CANARIES["miner"], str(CANARIES["vram"]), "GeForce"):
        assert needle not in out


def test_with_the_store_reduced_the_disk_holds_no_exact_card(server, monkeypatch):
    monkeypatch.setattr(cs, "REDUCED_STORE", True)
    srv, db = server
    _post(srv, BODY, proven=CANARIES["miner"])
    text = db.read_text("utf-8")
    assert "GeForce" not in text and "RTX 4090" not in text
    assert str(CANARIES["vram"]) not in text and str(CANARIES["ram"]) not in text
    assert "tflops" not in text
    assert json.loads(text)[cs.KEY_PROVEN + CANARIES["miner"]]["kit_version"] == 31
    assert cs._CARD_NAMES[cs.KEY_PROVEN + CANARIES["miner"]] == BODY["gpu"]


def test_reading_the_reduced_store_again_keeps_the_exact_name_in_memory(server, monkeypatch):
    monkeypatch.setattr(cs, "REDUCED_STORE", True)
    srv, _ = server
    _post(srv, BODY, proven="dm1a")
    _post(srv, dict(BODY, node_id="m-b", machine="b"), proven="dm1b")
    assert cs._CARD_NAMES[cs.KEY_PROVEN + "dm1a"] == BODY["gpu"], "a family must not replace the name"


def test_a_restart_on_a_reduced_store_keeps_no_family_as_a_name(server, monkeypatch):
    monkeypatch.setattr(cs, "REDUCED_STORE", True)
    srv, _ = server
    _post(srv, BODY, proven="dm1a")
    cs._CARD_NAMES.clear()
    cs._load_strict()
    assert not cs._CARD_NAMES


def test_an_unsigned_report_leaves_no_name_in_memory(server, monkeypatch):
    monkeypatch.setattr(cs, "REDUCED_STORE", True)
    srv, _ = server
    _post(srv, BODY)
    assert not cs._CARD_NAMES


def test_a_name_leaves_memory_with_its_record(server, monkeypatch):
    monkeypatch.setattr(cs, "REDUCED_STORE", True)
    srv, db = server
    cs._CARD_NAMES["signed::dm1gone"] = "NVIDIA GeForce RTX 3060"
    _post(srv, BODY, proven=CANARIES["miner"])
    assert "signed::dm1gone" not in cs._CARD_NAMES


def test_without_the_switch_the_disk_keeps_the_exact_report(server):
    srv, db = server
    _post(srv, BODY, proven=CANARIES["miner"])
    assert "GeForce" in db.read_text("utf-8")


def test_the_switch_reduces_the_records_written_before_it_at_the_next_deposit(server, monkeypatch):
    srv, db = server
    old = dict(BODY, node_id="m-old", machine="box-old")
    _post(srv, old, proven="dm1old")
    assert "GeForce" in db.read_text("utf-8")
    monkeypatch.setattr(cs, "REDUCED_STORE", True)
    _post(srv, BODY, proven=CANARIES["miner"])
    text = db.read_text("utf-8")
    assert "GeForce" not in text
    assert json.loads(text)[cs.KEY_PROVEN + "dm1old"]["gpu"] == "NVIDIA RTX 40 series"
    assert cs._CARD_NAMES[cs.KEY_PROVEN + "dm1old"] == BODY["gpu"], "the switch does not cost an hour of TFLOPS"


def test_an_unknown_card_is_said_once_for_a_proven_report_and_never_for_an_unsigned_one(server, monkeypatch, capsys):
    monkeypatch.setattr(cs, "REDUCED_STORE", True)
    srv, _ = server
    _post(srv, dict(BODY, gpu="NVIDIA GeForce RTX 7777"))
    assert "RTX 7777" not in capsys.readouterr().out
    _post(srv, dict(BODY, gpu="NVIDIA GeForce RTX 8888"), proven="dm1a")
    assert "RTX 8888" in capsys.readouterr().out


def test_metrics_carry_no_private_value_and_no_false_zero(server, monkeypatch):
    srv, _ = server
    monkeypatch.setattr(cs, "PRIVATE_ROWS", True)
    _post(srv, BODY, proven=CANARIES["miner"])
    metrics = _get(srv, "/metrics")
    for needle in (CANARIES["node"], CANARIES["machine"], CANARIES["miner"], str(CANARIES["vram"]), "GeForce"):
        assert needle not in metrics
    assert "dendra_capacity_machines" not in metrics
    page = _get(srv, "/capacity")
    for needle in (CANARIES["node"], CANARIES["machine"], CANARIES["miner"], str(CANARIES["vram"]), "GeForce"):
        assert needle not in page


def test_the_metric_says_the_rounded_count_once_it_has_one(server):
    srv, _ = server
    for i in range(7):
        _post(srv, dict(BODY, node_id="m-%d" % i, machine="box-%d" % i), proven="dm1%03d" % i)
    assert "dendra_capacity_machines 5\n" in _get(srv, "/metrics")


@pytest.mark.parametrize("variable,attribute", [("DENDRA_CAPACITY_PRIVATE_ROWS", "PRIVATE_ROWS"), ("DENDRA_CAPACITY_REDUCED_STORE", "REDUCED_STORE")])
def test_each_switch_answers_to_its_own_variable(variable, attribute):
    code = ("import importlib.util, sys; p = sys.argv[1]; "
            "s = importlib.util.spec_from_file_location('c', p); m = importlib.util.module_from_spec(s); "
            "sys.modules['c'] = m; s.loader.exec_module(m); print(m.PRIVATE_ROWS, m.REDUCED_STORE)")
    subject = cs.__spec__.origin
    env = {k: v for k, v in os.environ.items() if not k.startswith("DENDRA_CAPACITY_")}
    env[variable] = "1"
    out = subprocess.run([sys.executable, "-c", code, subject], cwd=str(Path(subject).resolve().parent), env=dict(env, PYTHONPATH=os.pathsep.join(sys.path)),
                         capture_output=True, text=True, timeout=30)
    assert out.returncode == 0, out.stderr[-300:]
    want = {"PRIVATE_ROWS": "True False", "REDUCED_STORE": "False True"}[attribute]
    assert out.stdout.strip() == want


def test_a_switch_with_another_value_stops_the_service(monkeypatch):
    monkeypatch.setenv("DENDRA_X", "yes")
    with pytest.raises(SystemExit):
        cs._switch("DENDRA_X")

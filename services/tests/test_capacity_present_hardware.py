# -*- coding: utf-8 -*-
"""What the network holds now: the hardware of the identities the chain saw present, and its theoretical TFLOPS.

A report stays live for a day, so the `verified` totals still hold a machine that left this morning. The block
`present_hardware` sums only the live signed reports whose identity meets the keeper's presence rule at the block being served.
Its TFLOPS come from the exact card names, which are never published, and only rounded totals leave.
The shipped `_clean` and `aggregate` are driven in-process, the readers stubbed. The subject can be pointed at a
mutated copy (DENDRA_CAPACITY_SERVER_FILE) so a harness can show each case turns red.
"""
import importlib.util
import json
import os
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

import gpu_tflops  # noqa: E402

if os.environ.get("DENDRA_CAPACITY_SERVER_FILE"):
    _spec = importlib.util.spec_from_file_location("capacity_server", os.environ["DENDRA_CAPACITY_SERVER_FILE"])
    cs = importlib.util.module_from_spec(_spec)
    sys.modules["capacity_server"] = cs
    _spec.loader.exec_module(cs)
else:
    import capacity_server as cs  # noqa: E402

CHAIN = {"measured": True, "registered": 9, "present": 2}
RTX4090 = gpu_tflops.tflops_of("NVIDIA GeForce RTX 4090")
GB = 1024


def _report(mid, gpu="NVIDIA GeForce RTX 4090", machine=None, share=None, count=1, vram=24576, ram=65536, cores=16, age=0):
    body = {"node_id": "n-" + mid, "machine": machine or "machine" + mid,
            "backend": "gpu" if gpu else "cpu", "gpu": gpu, "gpu_count": count if gpu else 0,
            "vram_mb": vram, "ram_mb": ram, "cpu_cores": cores, "tier": 3, "model": "mistral-nemo", "can_judge": False,
            "judge_backend": "none", "miner_ids": [mid]}
    if share:
        body["host_share"] = share
    rep = cs._clean(json.loads(json.dumps(body)))
    rep["_proven"] = mid
    rep["ts"] = time.time() - age
    return rep


def _crowd(n, **kw):
    return [_report("crowd%d" % i, **kw) for i in range(n)]


def _aggregate(monkeypatch, reports, present, chain=CHAIN):
    monkeypatch.setattr(cs, "_onchain_miner_ids", lambda: {r["_proven"] for r in reports})
    chain = cs.PresenceSnapshot(chain, present)
    store = {cs.storage_key(r): r for r in reports}
    if cs.REDUCED_STORE:
        monkeypatch.setattr(cs, "_CARD_NAMES", {})
        for key, report in store.items():
            cs._keep_card_name(key, report)
        store = {key: cs._reduced(report) for key, report in store.items()}
    return cs.aggregate(store, chain)


def _block(monkeypatch, reports, present=None, chain=CHAIN):
    if present is None:
        present = {r["_proven"] for r in reports}
    return _aggregate(monkeypatch, reports, present, chain)["present_hardware"]


def _down(value, step):
    return int(value // step) * step


def test_only_what_the_chain_saw_present_counts(monkeypatch):
    reports = _crowd(40, vram=24576, ram=65536, cores=16) + [_report("gone", vram=262144, ram=4096 * GB, cores=512)]
    b = _block(monkeypatch, reports, {r["_proven"] for r in reports} - {"gone"})
    assert b["measured"] is True
    assert b["vram_total_mb"] == _down(40 * 24576, cs.VRAM_STEP_MB)
    assert b["ram_total_mb"] == _down(40 * 65536, cs.RAM_STEP_MB)
    assert b["cpu_cores_total"] == _down(40 * 16, cs.CORES_STEP)


def test_a_stale_report_of_a_present_identity_does_not_count(monkeypatch):
    reports = _crowd(40) + [_report("old", vram=262144, age=cs.STALE_S + 60)]
    assert _block(monkeypatch, reports)["vram_total_mb"] == _down(40 * 24576, cs.VRAM_STEP_MB)


def test_judges_are_the_active_cpu_ones_present(monkeypatch):
    def judge(mid, role="active", backend="cpu"):
        rep = _report(mid)
        rep["judge_role"], rep["judge_backend"] = role, backend
        return rep
    # fifteen real ones, a whole step: one more of either wrong kind would cross the rounding up
    reports = [judge("a%d" % i) for i in range(15)] + [judge("b", role="off"), judge("c", backend="gpu"), judge("gone")]
    b = _block(monkeypatch, reports, {r["_proven"] for r in reports} - {"gone"})
    assert b["judges_cpu_active"] == 15


# A judge present is never published as none: the count leaves in steps up, so one to four CPU judges read one step
# (rounded down they read 0, and the explorer and the Discord counter said no CPU judge was online). The step is the
# same width either way, so a reader comparing two blocks learns no more of one identity than before.
def test_a_present_cpu_judge_is_never_rounded_away(monkeypatch):
    def judge(mid):
        rep = _report(mid)
        rep["judge_role"], rep["judge_backend"] = "active", "cpu"
        return rep
    for n in range(0, 12):
        reports = _crowd(cs.PRESENT_MIN_IDENTITIES) + [judge("j%d" % i) for i in range(n)]
        got = _block(monkeypatch, reports)["judges_cpu_active"]
        assert got % 5 == 0 and n <= got < n + 5, (n, got)


def test_ram_and_cores_count_a_machine_once(monkeypatch):
    rig = [_report("r%d" % i, machine="rig", share=None if i == 0 else "secondary", ram=512 * GB, cores=256) for i in range(10)]
    b = _block(monkeypatch, rig)
    assert b["ram_total_mb"] == 512 * GB and b["cpu_cores_total"] == 256
    assert b["vram_total_mb"] == _down(10 * 24576, cs.VRAM_STEP_MB)


def test_totals_are_rounded_down_to_more_than_one_machine(monkeypatch):
    reports = _crowd(9)
    b = _block(monkeypatch, reports)
    assert b["tflops_total"] == _down(9 * RTX4090, cs.TFLOPS_STEP) and b["tflops_total"] <= 9 * RTX4090
    assert b["vram_total_mb"] % cs.VRAM_STEP_MB == 0 and b["ram_total_mb"] % cs.RAM_STEP_MB == 0
    assert b["cpu_cores_total"] % cs.CORES_STEP == 0 and b["judges_cpu_active"] % 5 == 0


# The step must be wider than any card, or the block says what one identity's card is by subtraction.
def test_the_tflops_step_is_wider_than_any_card():
    assert max(gpu_tflops.tflops_of(n) for n in gpu_tflops.CARDS) < cs.TFLOPS_STEP


# With a handful present, a total is those few machines: nothing is given.
def test_a_handful_of_identities_gives_no_total(monkeypatch):
    assert _block(monkeypatch, _crowd(cs.PRESENT_MIN_IDENTITIES - 1)) == {"measured": False}
    assert _block(monkeypatch, _crowd(cs.PRESENT_MIN_IDENTITIES))["measured"] is True


# A signature says who wrote a report, not that it is true: one identity cannot write the headline figure.
def test_one_report_cannot_write_the_totals(monkeypatch):
    big = _report("big", count=64, vram=1024 * GB * 2, ram=8000 * GB, cores=1024)
    b = _block(monkeypatch, _crowd(4, vram=0, ram=0, cores=0, gpu="") + [big])
    assert b["tflops_total"] <= cs.MAX_CARDS_PER_REPORT * RTX4090
    assert b["tflops_total"] >= cs.MAX_CARDS_PER_REPORT * RTX4090 - cs.TFLOPS_STEP
    assert b["vram_total_mb"] == cs.MAX_VRAM_PER_REPORT_MB
    assert b["ram_total_mb"] <= 1024 * GB and b["cpu_cores_total"] <= 256  # what `_public_row` already bounds


def test_incomplete_catalogue_withholds_the_total(monkeypatch):
    reports = _crowd(4) + [_report("c%d" % i, gpu="NVIDIA Future 9000") for i in range(6)]
    b = _block(monkeypatch, reports)
    assert b["tflops_total"] is None
    assert b["cards_not_in_table"] == 5  # rounded down to a multiple of five


def test_a_machine_behind_one_identity_counts_its_cards(monkeypatch):
    reports = _crowd(4, gpu="") + [_report("a", count=3)]
    assert _block(monkeypatch, reports)["tflops_total"] == _down(3 * RTX4090, cs.TFLOPS_STEP)


def test_a_machine_with_one_identity_per_card_does_not_count_twice(monkeypatch):
    rig = _crowd(4, gpu="") + [_report("a", machine="rig", count=3), _report("b", machine="rig", count=3, share="secondary"),
                               _report("c", machine="rig", count=3, share="secondary")]
    assert _block(monkeypatch, rig)["tflops_total"] == _down(3 * RTX4090, cs.TFLOPS_STEP)


# One slot of a rig is present, its two others are not: its report must not bring their cards back.
def test_absent_slots_do_not_come_back_through_the_card_count(monkeypatch):
    rig = _crowd(8, gpu="") + [_report("a", machine="rig", count=3), _report("b", machine="rig", count=3, share="secondary"),
                               _report("c", machine="rig", count=3, share="secondary")] + _crowd(2)
    # two ordinary cards and one slot present: three cards, not five
    reports = [_report("p%d" % i) for i in range(4)] + rig[8:11]
    present = {r["_proven"] for r in reports} - {"b", "c"}
    assert _block(monkeypatch, reports, present)["tflops_total"] == _down(5 * RTX4090, cs.TFLOPS_STEP)


def test_extra_cards_outside_the_table_are_counted_apart(monkeypatch):
    b = _block(monkeypatch, _crowd(4, gpu="") + [_report("a", gpu="NVIDIA Future 9000", count=5)])
    assert b["cards_not_in_table"] == 5 and b["tflops_total"] is None


def test_a_report_without_a_card_is_neither_a_card_nor_outside_the_table(monkeypatch):
    b = _block(monkeypatch, _crowd(6, gpu="", vram=0))
    assert b["cards_not_in_table"] == 0 and b["tflops_total"] == 0 and b["measured"] is True


# "nobody is present" and "the chain did not answer" must never look alike.
def test_a_failed_chain_reading_measures_nothing(monkeypatch):
    reports = _crowd(6)
    ids = {r["_proven"] for r in reports}
    for chain, present in (({"measured": False, "why": "x"}, ids), (CHAIN, None), ({}, ids)):
        monkeypatch.setattr(cs, "_onchain_miner_ids", lambda: ids)
        chain = cs.PresenceSnapshot(chain, present)
        assert cs.aggregate({cs.storage_key(r): r for r in reports}, chain)["present_hardware"] == {"measured": False}


def test_nobody_present_is_a_measured_zero(monkeypatch):
    b = _block(monkeypatch, _crowd(6), set(), dict(CHAIN, present=0))
    assert b["measured"] is True and b["vram_total_mb"] == 0 and b["tflops_total"] == 0


def test_an_unsigned_report_naming_a_present_identity_does_not_count(monkeypatch):
    forged = _report("crowd0", vram=262144)
    forged["_proven"] = ""
    forged["node_id"] = "forged"
    assert _block(monkeypatch, _crowd(40) + [forged], {"crowd%d" % i for i in range(40)})["vram_total_mb"] == _down(40 * 24576, cs.VRAM_STEP_MB)


# The card names stay inside: only totals leave, and the page keeps its family.
def test_no_exact_name_leaves(monkeypatch):
    doc = _aggregate(monkeypatch, _crowd(6), {"crowd%d" % i for i in range(6)})
    assert "GeForce" not in json.dumps(doc["present_hardware"])
    assert "GeForce" not in json.dumps(doc["nodes"])


# The figures themselves: cores x clock x 2, against the numbers read on the date the table gives.
def test_the_table_derives_each_figure():
    assert abs(gpu_tflops.tflops_of("NVIDIA GeForce RTX 4090") - 82.58) < 0.01
    assert abs(gpu_tflops.tflops_of("NVIDIA GeForce RTX 5090") - 104.88) < 0.01
    assert abs(gpu_tflops.tflops_of("NVIDIA GeForce RTX 3070 Ti") - 21.75) < 0.01


# No card the network has reported is left out: the names of the read of 6 November 2026, live and stale.
def test_every_card_seen_is_in_the_table():
    for name in ("RTX 4090", "RTX 5070 Ti", "RTX 5090", "RTX 3060 Ti", "RTX 3080", "RTX 4060 Ti", "RTX 4070 Ti",
                 "RTX 3060 Laptop GPU", "RTX 3070 Ti", "RTX 3080 Laptop GPU", "RTX 3090", "RTX 4070", "RTX 4070 SUPER",
                 "RTX 5080", "RTX 5080 Laptop GPU", "RTX 4070 Ti SUPER", "RTX 2080", "RTX 3070", "GTX 1650"):
        assert gpu_tflops.tflops_of("NVIDIA GeForce " + name) is not None, name
    for name in ("NVIDIA CMP 170HX", "NVIDIA CMP 50HX"):
        assert gpu_tflops.tflops_of(name) is not None, name


# A CMP card always counts unlocked, whatever memory it reports: that is how its owners run it.
def test_a_cmp_card_counts_unlocked(monkeypatch):
    assert abs(gpu_tflops.tflops_of("NVIDIA CMP 170HX") - 12.63) < 0.01
    for vram in (65536, 8192):
        reports = [_report(str(i), gpu="NVIDIA CMP 170HX", vram=vram) for i in range(20)]
        b = _block(monkeypatch, reports)
        assert b["tflops_total"] == 200 and b["cards_not_in_table"] == 0


# The prefix some drivers leave out does not make another card.
def test_the_prefix_is_optional():
    assert gpu_tflops.tflops_of("Tesla V100-SXM2-16GB") == gpu_tflops.tflops_of("NVIDIA Tesla V100-SXM2-16GB") is not None
    assert gpu_tflops.tflops_of("GeForce RTX 4090") == gpu_tflops.tflops_of("NVIDIA GeForce RTX 4090")


# Every family a machine could report, down to the data center.
def test_every_family_is_in_the_table():
    for name in ("CMP 30HX", "CMP 40HX", "CMP 50HX", "CMP 70HX", "CMP 90HX", "CMP 100HX", "CMP 170HX", "GeForce GTX 1080 Ti",
                 "TITAN RTX", "RTX A6000", "Quadro RTX 5000", "L40S", "A100-SXM4-40GB", "H100 80GB HBM3", "Tesla T4"):
        assert gpu_tflops.tflops_of(name) is not None, name


def test_an_unknown_card_is_said_once_and_cleanly(monkeypatch, capsys):
    cs._TFLOPS_UNKNOWN.clear()
    reports = [_report(str(i)) for i in range(6)]
    for r in reports:
        r["gpu"] = "NVIDIA Future\n9000 \x1b[2J\ud800 `x`"
    _block(monkeypatch, reports)
    lines = [line for line in capsys.readouterr().out.splitlines() if "TFLOPS table" in line]
    assert len(lines) == 1 and "`" not in lines[0] and "\x1b" not in lines[0]
    assert lines[0].endswith("NVIDIA Future9000 2J x")
    monkeypatch.setattr(cs, "_TFLOPS_UNKNOWN_MAX", 0)
    cs._TFLOPS_UNKNOWN.clear()
    _block(monkeypatch, reports)
    assert "TFLOPS table" not in capsys.readouterr().out


def test_a_name_outside_the_table_is_never_guessed():
    for name in ("NVIDIA Future 9000", "RTX 4090", "nvidia geforce rtx 4090", "NVIDIA GeForce RTX 4090 ", "", None, 4090, ["x"]):
        assert gpu_tflops.tflops_of(name) is None


def test_every_row_names_its_source():
    for name, (cores, ghz, source) in gpu_tflops.CARDS.items():
        assert source.startswith("https://"), name
        assert 8 <= cores <= 60000 and 0.2 <= ghz <= 4, name
    assert gpu_tflops.READ_ON == "2026-11-06"


def test_catalogue_coverage_before_rounding(monkeypatch):
    for known in (0, 4, 5):
        reports = _crowd(known) + [_report("unknown%d" % i, gpu="NVIDIA Future 9000") for i in range(5 - known)]
        block = _block(monkeypatch, reports)
        assert block["measured"] and block["cards_not_in_table"] == (5 if known == 0 else 0)
        expected = _down(5 * RTX4090, cs.TFLOPS_STEP) if known == 5 else None
        assert block["tflops_total"] == expected


def test_reported_gpu_without_a_name_withholds_tflops(monkeypatch):
    nameless = _report("unnamed", gpu="")
    nameless.update(backend="gpu", gpu_count=1)
    block = _block(monkeypatch, _crowd(4) + [nameless])
    assert block["measured"] and block["tflops_total"] is None

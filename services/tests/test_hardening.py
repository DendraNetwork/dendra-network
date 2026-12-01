"""Hardening tests: secure memory, core-dump suppression, software attestation."""
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from modea import hardening
from modea.hardening import SecureBytes, build_manifest, self_attest


def test_securebytes_roundtrip_and_zeroize():
    sb = SecureBytes.copy_from(b"secret-4471-A")
    assert sb.view() == b"secret-4471-A"
    sb.close()
    assert all(b == 0 for b in sb.buf)          # zeroized after close


def test_securebytes_context_manager():
    with SecureBytes.copy_from(b"abc") as sb:
        assert sb.view() == b"abc"
    assert all(b == 0 for b in sb.buf)


def test_self_attest_ok():
    manifest = build_manifest()
    ok, mismatches = self_attest(manifest)
    assert ok and mismatches == []


def test_self_attest_detects_tamper():
    manifest = build_manifest()
    # simulate a tampered binary by falsifying the expected hash of one file
    name = next(iter(manifest))
    manifest[name] = "0" * 64
    ok, mismatches = self_attest(manifest)
    assert not ok and name in mismatches


def test_harden_process_runs():
    rep = hardening.harden_process()
    assert "platform" in rep and "memory_locking" in rep and "core_dumps_disabled" in rep


# --------------------------- best-effort zeroisation --------------------------
def test_best_effort_wipe_bytearray():
    ba = bytearray(b"\xaa" * 48)
    assert hardening.best_effort_wipe(ba) is True
    assert all(b == 0 for b in ba)


def test_best_effort_wipe_empty_and_none():
    assert hardening.best_effort_wipe(b"") is True
    assert hardening.best_effort_wipe(None) is False


def test_best_effort_wipe_bytes_does_not_raise():
    # Immutable bytes: best effort, so it may fail depending on the interpreter, but it must never raise.
    data = bytes(bytearray(b"secret-prompt-xyz"))
    res = hardening.best_effort_wipe(data)
    assert res in (True, False)


def test_securebytes_view_into_zerocopy():
    with SecureBytes.copy_from(b"abc123") as sb:
        mv = sb.view_into()
        assert bytes(mv) == b"abc123"
        del mv  # release the view before leaving the with block, or resize raises BufferError
    assert all(b == 0 for b in sb.buf)

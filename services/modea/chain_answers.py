"""Structured fields read from chain CLI answers."""
import json
import re


def _object(text):
    try:
        doc = json.loads(text)
    except (TypeError, ValueError):
        return None
    return doc if isinstance(doc, dict) else None


def tx_record(text):
    """A CLI TxResponse must identify a complete transaction hash."""
    doc = _object(text)
    if doc is None or not isinstance(doc.get("txhash"), str):
        return None
    return doc if re.fullmatch(r"[A-Fa-f0-9]{64}", doc["txhash"]) else None


def _uint(value):
    if isinstance(value, bool) or not isinstance(value, (int, str)):
        return None
    if not re.fullmatch(r"[0-9]+", str(value)):
        return None
    return int(value)


def tx_hash(text):
    doc = tx_record(text)
    return doc["txhash"] if doc is not None else None


def tx_code(text):
    """A missing proto3 code is zero only inside a readable TxResponse."""
    doc = tx_record(text)
    if doc is None:
        return None
    code = _uint(doc.get("code", 0))
    return code if code is not None and code <= 0xffffffff else None


def tx_height(text, expected_hash):
    """A height for the requested hash, independent of whether its code is readable."""
    doc = tx_record(text)
    if doc is None or doc["txhash"].lower() != str(expected_hash).lower():
        return None
    height = _uint(doc.get("height", 0))
    return height if height is not None and height <= 0x7fffffffffffffff else None


def tx_reason(text):
    doc = tx_record(text)
    if doc is None:
        return None
    reason = doc.get("raw_log", "")
    return reason if isinstance(reason, str) else None


def params_record(text):
    doc = _object(text)
    if doc is None:
        return None
    params = doc.get("params")
    return params if isinstance(params, dict) else None


def simulation_gas_used(text):
    """Gas used in the SDK SimulateResponse; no gas_info means no reading."""
    doc = _object(text)
    if doc is None:
        return None
    info = doc.get("gas_info")
    if not isinstance(info, dict):
        return None
    used = _uint(info.get("gas_used", 0))
    return used if used is not None and used <= 0xffffffffffffffff else None


def commit_result(text):
    """A result commitment, empty for a read absence, or None for an unknown answer."""
    try:
        doc = json.loads(text)
    except (TypeError, ValueError):
        return None
    if not isinstance(doc, dict) or "commit" not in doc:
        return None
    rec = doc["commit"]
    if rec is None:
        return ""
    if not isinstance(rec, dict):
        return None
    result = rec.get("resultCommit", rec.get("result_commit", ""))
    return result if isinstance(result, str) else None

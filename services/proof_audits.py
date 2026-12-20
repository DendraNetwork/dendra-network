"""Read aggregate jury activity from the access node."""

import base64
from collections import Counter
from datetime import datetime
from http.client import HTTPConnection
import json
import socket
from urllib.parse import quote, urlencode

from c3_gate import _count, _search_heights

DAY_S = 24 * 60 * 60
SUSPENDED_AUDIT_QUORUM = 2147483647  # Proposal 6 (R345).
REPLY_LIMIT = 4 * 1024 * 1024
BLOCK_EVENTS = {
    "audit_requested": "committee", "redo_committee_anchored": "committee",
    "audit_round_opened": "replacements", "audit_rejudged": "commit_end",
    "audit_draw_deferred": "eligibles", "audit_retention_unwound": "job_id",
}
TX_EVENTS = ("verdict_sealed", "verdict_revealed")
VOTES = {"VERDICT_VOTE_VALID": "valid", "VERDICT_VOTE_INVALID": "invalid",
         "VERDICT_VOTE_ABSTAIN": "abstained", "VERDICT_VOTE_ABSTAIN_ANSWER": "abstained"}


def socket_rpc_reader(path):
    class UnixHTTPConnection(HTTPConnection):
        def connect(self):
            self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            self.sock.settimeout(self.timeout)
            self.sock.connect(path)

    def rpc(route, params):
        conn = UnixHTTPConnection("localhost", timeout=5)
        try:
            conn.request("GET", route + ("?" + urlencode(params) if params else ""))
            response = conn.getresponse()
            if response.status != 200:
                raise ValueError("the proof socket refused the RPC read")
            raw = response.read(REPLY_LIMIT + 1)
            if len(raw) > REPLY_LIMIT:
                raise ValueError("proof RPC reply exceeds its limit")
            doc = json.loads(raw)
            if doc.get("error") is not None or not isinstance(doc["result"], dict):
                raise ValueError("the proof RPC reply has no result")
            return doc["result"]
        finally:
            conn.close()
    return rpc


def first_window_height(low, high, end, block_time):
    """Find the first block within 24 hours of the pinned head."""
    while low < high:
        mid = (low + high) // 2
        if block_time(mid) < end - DAY_S:
            low = mid + 1
        else:
            high = mid
    return low


def _uint(raw):
    if type(raw) not in (str, int) or not str(raw).isascii() or not str(raw).isdigit():
        raise ValueError("expected an unsigned chain number")
    return int(raw)


def _stored_uint(rpc, key, height):
    result = rpc("/abci_query", {"path": '"/store/jobs/key"', "data": "0x" + key.encode().hex(),
                                "height": str(height)})["response"]
    if (_uint(result.get("code", 0)) != 0 or _uint(result["height"]) != height
            or base64.b64decode(result["key"], validate=True) != key.encode()):
        raise ValueError("jobs store read does not match the key and height")
    raw = base64.b64decode(result.get("value") or "", validate=True)
    if raw and len(raw) != 8:
        raise ValueError("the stored number has the wrong width")
    return int.from_bytes(raw, "big") if raw else None


def judge_snapshot(height, miners, rest, rpc):
    """Count registered, declared judges and read the chain's presence rule at one height."""
    out = {"read_at_height": height, "judges_declared": None, "judges_present": None,
           "quorum_required": None}
    try:
        params = rest("/dendra/jobs/v1/params", 5, height=height)["params"]
        out["quorum_required"] = _uint(params["audit_min_quorum"]) or None
        window = _uint(params["avail_epoch_blocks"])
        if miners is None:
            return out
        declared, present = 0, 0
        for miner in miners:
            mid = miner["miner_id"]
            if not isinstance(mid, str) or not mid:
                raise ValueError("miner id missing")
            judge = rest("/dendra/jobs/v1/miner_judge/" + quote(mid, safe=""), 5, height=height)
            role = judge.get("declared", False)
            if type(role) is not bool:
                raise ValueError("invalid judge declaration")
            if not role:
                continue
            declared += 1
            if window:
                epoch = height // window
                last = _stored_uint(rpc, "miner_last_present_epoch/value/" + mid, height)
                if last is None or last + 1 < epoch:
                    registration = _stored_uint(rpc, "miner_registered_height/value/" + mid, height)
                    if registration is None or registration // window + 1 < epoch:
                        continue
                present += 1
        out.update(judges_declared=declared, judges_present=present if window else None)
    except (AttributeError, KeyError, TypeError, ValueError, OSError):
        pass
    return out


def _attrs(event):
    pairs = [(a["key"], a["value"]) for a in event["attributes"]]
    attrs = dict(pairs)
    if len(attrs) != len(pairs):
        raise ValueError("duplicated event attributes")
    return attrs


def _tx_rows(rpc, lo, hi, kind):
    query = f"{kind}.job_id EXISTS AND tx.height >= {lo} AND tx.height <= {hi}"
    seen = set()
    for page in range(1, 51):
        doc = rpc("/tx_search", {"query": f'"{query}"', "page": str(page), "per_page": "20",
                                 "order_by": '"asc"'})
        total = _uint(doc["total_count"])
        for tx in doc.get("txs") or ():
            height, tx_hash = _uint(tx["height"]), tx["hash"]
            if tx_hash in seen or not lo <= height <= hi:
                raise ValueError("unexpected transaction search result")
            seen.add(tx_hash)
            result = tx["tx_result"]
            if _uint(result.get("code", 0)) == 0:
                events = [event for event in result["events"] if event["type"] == kind]
                if not events:
                    raise ValueError("the indexed transaction has no matching event")
                for event in events:
                    yield height, kind, _attrs(event)
        if len(seen) == total:
            return
        if len(seen) > total or not doc.get("txs"):
            break
    raise ValueError("incomplete transaction index read")


def _event_rows(rpc, lo, hi):
    heights = set()
    for kind, field in BLOCK_EVENTS.items():
        query = f"{kind}.{field} EXISTS AND block.height >= {lo} AND block.height <= {hi}"
        found, complete = _search_heights(rpc, query, per_page=10, max_pages=60)
        if not complete or any(not lo <= h <= hi for h in found):
            raise ValueError("incomplete block event index read")
        heights.update(found)
    for height in sorted(heights):
        block = rpc("/block_results", {"height": str(height)})
        if _uint(block["height"]) != height:
            raise ValueError("unexpected block result height")
        for event in block["finalize_block_events"]:
            kind = event["type"]
            if kind in BLOCK_EVENTS:
                attrs = _attrs(event)
                if BLOCK_EVENTS[kind] in attrs:
                    yield height, kind, attrs
    for kind in TX_EVENTS:
        yield from _tx_rows(rpc, lo, hi, kind)


def _tally(events, models):
    counts = Counter()
    eligible, unwinds = {}, set()
    for kind, attrs in events:
        if kind in ("audit_requested", "redo_committee_anchored", "audit_round_opened", "audit_rejudged"):
            field = "replacements" if kind == "audit_round_opened" else "committee"
            counts["seats_assigned"] += len(attrs[field].split(",")) if attrs[field] else 0
        elif kind == "verdict_sealed":
            counts["seats_committed"] += 1
        elif kind == "verdict_revealed":
            counts["seats_revealed"] += 1
            counts[VOTES[attrs["vote"]]] += 1
        elif kind == "audit_retention_unwound":
            unwinds.add(attrs["job_id"])
        elif kind == "audit_draw_deferred" and "eligibles" in attrs:
            model = models.get(attrs["job_id"])
            if model is not None and all(model):
                eligible[model] = (_uint(attrs["eligibles"]), _uint(attrs["floor"]))
    return counts, eligible, unwinds


def _summary(counts, eligible, unwinds, without_jury, models):
    pairs = {model for model in models.values() if all(model)}
    return {key: counts[key] for key in ("seats_assigned", "seats_committed", "seats_revealed")} | {
        "verdicts": {key: counts[key] for key in ("valid", "invalid", "abstained")},
        "unwound_without_jury": len(unwinds & without_jury) if without_jury is not None else None,
        "eligible_by_model": [
            {"judge_model": judge, "embedding_model": embed, "eligible": count,
             "quorum_required": None if floor == SUSPENDED_AUDIT_QUORUM else floor}
            for judge, embed in sorted(pairs)
            for count, floor in [eligible.get((judge, embed), (None, None))]
        ],
    }


def read_window(rpc, height, models, without_jury, cache, clock):
    """Advance the indexed window in bounded chunks and publish only a complete read."""
    def block_time(h):
        header = rpc("/header", {"height": str(h)})["header"]
        if header["chain_id"] != "dendra" or _uint(header["height"]) != h:
            raise ValueError("unexpected block header")
        return datetime.fromisoformat(header["time"]).timestamp()

    status = rpc("/status", {})
    sync = status["sync_info"]
    if (status["node_info"]["network"] != "dendra" or _uint(sync["latest_block_height"]) < height
            or _count(rpc, f"block.height = {height}") != 1):
        return None
    oldest = _uint(sync["earliest_block_height"])
    end = block_time(height)
    if oldest != 1 and block_time(oldest) > end - DAY_S:
        return None
    start = first_window_height(oldest, height, end, block_time)
    chain = sync["earliest_block_hash"]
    if cache.get("chain") != chain or not start - 1 <= cache["through"] <= height:
        cache.clear()
        cache.update(chain=chain, through=start - 1, blocks={})
    blocks = cache["blocks"]
    for h in list(blocks):
        if h < start:
            del blocks[h]
    deadline = clock() + 8
    while cache["through"] < height:
        lo = cache["through"] + 1
        hi = min(height, lo + 127)
        by_height = {}
        for h, kind, attrs in _event_rows(rpc, lo, hi):
            by_height.setdefault(h, []).append((kind, attrs))
        blocks.update({h: _tally(events, models) for h, events in by_height.items()})
        cache["through"] = hi
        if hi < height and clock() >= deadline:
            return None
    counts, eligible, unwinds = Counter(), {}, set()
    for h in sorted(blocks):
        c, e, u = blocks[h]
        counts.update(c)
        eligible.update(e)
        unwinds.update(u)
    return _summary(counts, eligible, unwinds, without_jury, models) | {
        "from_height": start, "through_height": height, "ends_at_epoch": int(end),
    }

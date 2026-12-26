"""The height the mainnet jobs are listed at (`the_proof.py::_mainnet_jobs_head`).

A node serves its latest height from a flat index and every older one by walking its tree, about ten times
slower. A listing at one height is quick only until the next block, so it starts right after one, at a height
the listing's own node has applied: the RPC status counts a block as soon as it is stored, and a read pinned
there is refused for a moment.
"""
import importlib
import importlib.util
import inspect
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

STATUS = "/cosmos/base/node/v1beta1/status"
BLOCKS = "/cosmos/base/tendermint/v1beta1/blocks/"


class Node:
    """An RPC and a REST on one fake clock. `blocks` maps a height to (stored at, applied at)."""

    def __init__(self, blocks, chain="dendra", rest_lag=0, silent=(), says=None):
        self.blocks, self.chain, self.rest_lag, self.silent = blocks, chain, rest_lag, set(silent)
        self.now, self.asked, self.says = 0.0, 0, says

    def monotonic(self):
        return self.now

    def time(self):
        return self.now

    def sleep(self, seconds):
        assert 0 < seconds <= 1, "a listing that polls once in a while starts late"
        self.now += seconds
        assert self.now < 100, "waits for ever"

    def stored(self):
        return max(h for h, (at, _) in self.blocks.items() if at <= self.now)

    def applied(self):
        return max(h for h, (_, at) in self.blocks.items() if at <= self.now) - self.rest_lag

    def head(self):
        return self.stored(), 1_800_000_000 + int(self.now), "dendra"

    def rest(self, path, t=20, **kw):
        if path == STATUS:
            self.asked += 1
            return None if self.asked in self.silent else {"height": self.says or str(self.applied())}
        assert path.startswith(BLOCKS), path
        height = int(path[len(BLOCKS):])
        return {"block": {"header": {"height": str(height), "chain_id": self.chain,
                                     "time": "2026-12-23T05:00:00Z"}}}


def head_of(proof, mp, node):
    mp.setattr(proof, "time", node)
    mp.setattr(proof.dc, "head_with_network", node.head)
    mp.setattr(proof.dc, "rest_json", node.rest)
    return proof._mainnet_jobs_head()


def chk_the_jobs_are_listed_right_after_a_new_block(proof, mp):
    node = Node({100: (0, 0), 101: (3.2, 3.3), 102: (8.2, 8.3)})
    assert head_of(proof, mp, node) == 101
    assert 3.3 <= node.now < 3.6, f"the listing starts {node.now - 3.3:.1f} s after the block"


def chk_a_block_that_is_stored_and_not_applied_is_not_listed(proof, mp):
    node = Node({100: (-4, -4), 101: (0, 0.4), 102: (5, 5.4)})
    height = head_of(proof, mp, node)
    assert height == 101 == node.applied(), "a read at a height the node has not applied is refused"


def chk_a_chain_that_has_stopped_is_listed_where_it_stands(proof, mp):
    node = Node({99: (-9, -9), 100: (-4, -4)})
    assert head_of(proof, mp, node) == 100
    assert node.now <= 20, "a build does not wait for a block that never comes"
    node = Node({99: (-9, -9), 100: (-4, 10**9)})
    assert head_of(proof, mp, node) == 99, "the last block was stored and never applied"


def chk_a_node_that_does_not_say_its_height_is_listed_at_the_head(proof, mp):
    node = Node({100: (0, 0), 101: (3, 3)}, silent=range(1, 1000))
    assert head_of(proof, mp, node) == 100
    assert node.now == 0, "nothing to wait for"


def chk_a_height_of_zero_is_no_height(proof, mp):
    node = Node({100: (0, 0), 101: (3, 3)}, says="0")
    assert head_of(proof, mp, node) == 100
    assert node.now == 0, "nothing to wait for"


def chk_one_answer_missed_while_waiting_changes_nothing(proof, mp):
    node = Node({100: (0, 0), 101: (3, 3)}, silent={2, 3, 4})
    assert head_of(proof, mp, node) == 101


def chk_a_listing_node_behind_the_head_is_refused(proof, mp):
    with pytest.raises(proof.Unmeasured):
        head_of(proof, mp, Node({100: (0, 0), 101: (3, 3)}, rest_lag=9))


def chk_another_chain_is_refused(proof, mp):
    with pytest.raises(proof.Unmeasured):
        head_of(proof, mp, Node({100: (0, 0), 101: (3, 3)}, chain="dendra-test"))


CHECKS = {name[4:]: fn for name, fn in sorted(globals().items()) if name.startswith("chk_")}

# (id, text of the_proof.py to replace once, its replacement, the check that must then fail)
FAULTS = [
    ("listed-at-once", "while before is not None and applied == before and time.monotonic() < deadline:",
     "while False:", "the_jobs_are_listed_right_after_a_new_block"),
    ("listed-at-the-stored-height", "        height = applied\n", "        pass\n",
     "the_jobs_are_listed_right_after_a_new_block"),
    ("waits-for-ever", " and time.monotonic() < deadline:", ":", "a_chain_that_has_stopped_is_listed_where_it_stands"),
    ("missed-answer-ends-the-wait", "applied = _applied_height() or before", "applied = _applied_height()",
     "one_answer_missed_while_waiting_changes_nothing"),
    ("silent-node-waited-for", "while before is not None and applied == before and", "while applied == before and",
     "a_node_that_does_not_say_its_height_is_listed_at_the_head"),
    ("zero-read-as-a-height", 'return _known_height(_count_of(status.get("height"))) if',
     'return _count_of(status.get("height")) if', "a_height_of_zero_is_no_height"),
    ("a-node-far-behind-accepted", "if applied < height - 1:", "if False:",
     "a_listing_node_behind_the_head_is_refused"),
    ("a-block-not-applied-yet-refused", "if applied < height - 1:", "if applied < height:",
     "a_chain_that_has_stopped_is_listed_where_it_stands"),
    ("any-chain-accepted", 'if chain != "dendra" or block_height != height:', "if block_height != height:",
     "another_chain_is_refused"),
    ("polls-once-in-a-while", "NEXT_BLOCK_POLL_S = 0.1", "NEXT_BLOCK_POLL_S = 0.9",
     "the_jobs_are_listed_right_after_a_new_block"),
]


@pytest.mark.parametrize("name", sorted(CHECKS))
def test_the_listing_height(name, monkeypatch):
    CHECKS[name](importlib.import_module("the_proof"), monkeypatch)


@pytest.mark.parametrize("tag,old,new,check", FAULTS, ids=[f[0] for f in FAULTS])
def test_a_deliberate_fault_is_caught(tag, old, new, check, tmp_path, monkeypatch):
    text = inspect.getsource(importlib.import_module("the_proof"))
    assert text.count(old) == 1, f"{tag}: the text to replace occurs {text.count(old)} times in the_proof.py"
    path = tmp_path / "the_proof_fault.py"
    path.write_text(text.replace(old, new), encoding="utf-8")
    spec = importlib.util.spec_from_file_location("the_proof_" + tag.replace("-", "_"), path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    with pytest.raises((AssertionError, mod.Unmeasured, pytest.fail.Exception)):
        CHECKS[check](mod, monkeypatch)

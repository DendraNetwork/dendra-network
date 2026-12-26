"""Bench of what The Proof publishes about audits and commits, and of how it reads the commits.

Three parts, each driving the shipped code of `the_proof.py`:
  - the listing of the commits (`_read_commits`), against a fake REST that pages as the node does;
  - the opened audits grouped by outcome (`audit_outcomes`), checked against the chain's own counter;
  - the Nakamoto coefficient in its unit, and a height that was not read (null, never 0).

Every check is a function of the module under test. The cases run each check on the shipped module, and the
mutant cases run the check that must catch a deliberate fault on a copy of the module with that one fault,
expecting it to fail: a check that cannot fail verifies nothing.
"""
import base64
import importlib
import importlib.util
import os
import sys
import urllib.parse
from pathlib import Path

import pytest

DEFAULT = Path(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
# DENDRA_MODEA_DIR puts a copy of the modules first on the path (the mutation benches); the shipped directory stays
# behind it for the modules the copy does not hold. A copy without the_proof.py is refused: the bench would load the
# shipped file and pass with every sign of a measurement it did not make.
POINTED = os.environ.get("DENDRA_MODEA_DIR", "")
HERE = Path(POINTED) if POINTED else DEFAULT
SOURCE = HERE / "the_proof.py"
if not SOURCE.is_file():
    raise FileNotFoundError(f"DENDRA_MODEA_DIR={POINTED}: the_proof.py is not there, this bench would measure "
                            f"the shipped file instead")
sys.path.insert(0, str(DEFAULT))
if POINTED:
    sys.path.insert(0, POINTED)


# ---------------------------------------------------------------------------------------------------
# Checks on the listing of the commits, against a fake REST that pages as the node does.
# ---------------------------------------------------------------------------------------------------
def base_rows(jobs=300, epochs=40):
    rows = {}
    for e in range(100, 100 + epochs):
        rows[f"e{e}__reveals__m1"] = ""
    for i in range(jobs):
        rows[f"job{1000 + i}"] = "model-a" if i % 2 else "model-b"
        rows[f"job{1000 + i}__m{i % 5}"] = "model-a"
    return rows


class FakeRest:
    """Answers `/dendra/jobs/v1/commit?...` as the node does: ordered by key, `pagination.key` is the base64 of
    the first key of the page (inclusive), `pagination.limit` its number of rows. Any other query is an error:
    a node reaches an offset by walking every row before it, a few of those cost more than the whole listing."""

    def __init__(self, tp, rows):
        self.tp = tp
        self.rows = dict(rows)
        self.queries = []

    def __call__(self, target, t=20):
        self.queries.append(target)
        path, _, qs = target.partition("?")
        assert path == self.tp.dc._JOBS + "commit", path
        q = urllib.parse.parse_qs(qs, keep_blank_values=True, strict_parsing=True)
        assert set(q) <= {"pagination.limit", "pagination.key"}, q
        limit = int(q["pagination.limit"][0])
        ks = sorted(self.rows)
        start = 0
        if "pagination.key" in q:
            raw = base64.b64decode(q["pagination.key"][0], validate=True).decode()
            start = sum(1 for k in ks if k < raw)
        page = ks[start:start + limit]
        d = {"commit": [{"job_id": k, "model_id": self.rows[k], "kind": "semantic"} for k in page]}
        pg = {"next_key": None}
        if start + limit < len(ks):
            pg["next_key"] = base64.b64encode(ks[start + limit].encode()).decode()
        d["pagination"] = pg
        return d


def wired(tp, mp, rows):
    rest = FakeRest(tp, rows)
    mp.setattr(tp.dc, "_use_rest", lambda: True)
    mp.setattr(tp.dc, "rest_json", rest)
    mp.setattr(tp, "COMMIT_PAGE", 40)
    return rest


def wanted(rest):
    return [{"key": k, "model_id": v} for k, v in sorted(rest.rows.items())]


# Keys whose base64 holds '+' and '/', which a query string reads as a space and a separator unless escaped.
AWKWARD = {"job>>>": "model-a", "job???": "model-b", "job~~~": "model-a"}


def chk_the_whole_listing_is_read_by_page_key(tp, mp):
    rows = base_rows(jobs=60)
    rows.update(AWKWARD)
    rest = wired(tp, mp, rows)
    assert tp._read_commits() == wanted(rest)
    assert len(rest.queries) == -(-len(rows) // 40) > 3, "each page is asked for once"
    assert all("pagination.limit=40" in q for q in rest.queries)
    assert ["pagination.key=" in q for q in rest.queries] == [False] + [True] * (len(rest.queries) - 1)


def chk_the_page_key_is_escaped(tp, mp):
    rest = wired(tp, mp, AWKWARD)
    mp.setattr(tp, "COMMIT_PAGE", 1)                          # every page starts on an awkward key
    assert tp._read_commits() == wanted(rest)


def chk_a_row_that_arrives_during_the_read_is_in_this_build_or_the_next(tp, mp):
    rest = wired(tp, mp, base_rows(jobs=60))
    start = set(rest.rows)

    def arriving(target, t=20):
        if len(rest.queries) == 2:
            rest.rows["e100__reveals__m9"] = ""               # below the pages already read
            rest.rows["job9999"] = "model-a"                  # after them
        return rest(target, t)
    mp.setattr(tp.dc, "rest_json", arriving)
    assert {r["key"] for r in tp._read_commits()} == start | {"job9999"}
    assert tp._read_commits() == wanted(rest)


def chk_a_failed_page_gives_no_list(tp, mp):
    for failing in (1, 2, 4):
        rest = wired(tp, mp, base_rows(jobs=60))

        def one_page_fails(target, t=20, rest=rest, failing=failing):
            d = rest(target, t)
            return None if len(rest.queries) == failing else d
        mp.setattr(tp.dc, "rest_json", one_page_fails)
        assert tp._read_commits() is None, failing
        mp.setattr(tp.dc, "rest_json", rest)
        assert tp._read_commits() == wanted(rest)


def chk_a_commit_that_comes_back_is_no_reading(tp, mp):
    rest = wired(tp, mp, base_rows(jobs=60))

    def overlapping(target, t=20):
        d = rest(target, t)
        if len(rest.queries) == 2:
            d["commit"][0]["job_id"] = min(rest.rows)
        return d
    mp.setattr(tp.dc, "rest_json", overlapping)
    assert tp._read_commits() is None


def chk_a_listing_beyond_the_bound_is_refused(tp, mp):
    rest = wired(tp, mp, {f"job{1000 + i}": "model-a" for i in range(120)})
    mp.setattr(tp, "COMMIT_MAX_PAGES", 3)
    assert tp._read_commits() == wanted(rest)
    rest.rows["job2000"] = "model-a"
    assert tp._read_commits() is None, "a listing that is cut is no listing"


def chk_a_chain_without_a_commit_is_a_measured_zero(tp, mp):
    wired(tp, mp, {})
    assert tp._read_commits() == []
    mp.setattr(tp.dc, "rest_json", lambda target, t=20: {"pagination": {}})   # the CLI leaves out what is empty
    assert tp._read_commits() == []


def chk_malformed_rows_are_no_reading(tp, mp):
    def empty_key(d):
        d["commit"][0]["job_id"] = ""

    def model_is_a_number(d):
        d["commit"][0]["model_id"] = 7

    def no_row(d):
        d["commit"][0] = None

    def no_list(d):
        d["commit"] = {"job1": "model-a"}

    def text_for_pagination(d):
        d["pagination"] = "next"

    def no_pagination(d):
        del d["pagination"]

    def nothing(d):
        d.clear()

    def next_key_is_a_number(d):
        d["pagination"]["next_key"] = 7
    for damage in (empty_key, model_is_a_number, no_row, no_list, text_for_pagination, no_pagination, nothing,
                   next_key_is_a_number):
        rest = wired(tp, mp, base_rows(jobs=60))

        def damaged(target, t=20, rest=rest, damage=damage):
            d = rest(target, t)
            if len(rest.queries) == 2:
                damage(d)
            return d
        mp.setattr(tp.dc, "rest_json", damaged)
        assert tp._read_commits() is None, damage.__name__


def chk_counts_are_whole_numbers(tp, mp):
    f = tp._count_of
    assert f("12") == 12 and f(12) == 12 and f("0") == 0 and f(0) == 0
    for bad in (None, True, False, -1, "-1", "1.5", "", "x", 1.5, [], {}, chr(0x661) + chr(0x662)):
        assert f(bad) is None, bad


# ---------------------------------------------------------------------------------------------------
# Checks on the outcomes of the opened audits.
# ---------------------------------------------------------------------------------------------------
PAID = "open+paid+optimistic"
ONE_OF_EACH = [
    ("p", PAID + "+disputed", 1),                                    # audit_pending
    ("q", PAID + "+disputed+resolved+quorum", 2),                    # resolved_by_quorum
    ("n", PAID + "+disputed+resolved+noquorum", 3),                  # resolved_no_quorum
    ("a", PAID + "+disputed+resolved+adjudicated", 4),               # resolved_by_adjudication
    ("u", PAID + "+disputed+resolved+unwound", 5),                   # resolved_unwound
    ("m", PAID + "+disputed+resolved", 6),                           # resolved_unmarked
    ("w", PAID + "+resolved+unwound", 7),                            # unwound_after_deferral
]
NO_ORIGIN_NEEDED = {"noseed_unwound": [], "drawn": [], "unknown": []}
DEFERRED_8 = {"job_ids": [f"dn{i}" for i in range(8)], "audits_opened": 36}   # deferred_no_jury = 8; 36 in all


def jobs_of(spec):
    return [{"id": f"{tag}{i}", "state": st, "fee": 1, "slashes": []} for tag, st, n in spec for i in range(n)]


def outcomes(tp, spec=ONE_OF_EACH, **kw):
    kw.setdefault("deferred", DEFERRED_8)
    kw.setdefault("unwind_origin", NO_ORIGIN_NEEDED)
    return tp.build_proof(jobs_of(spec), {}, {}, 77, **kw)["audit_outcomes"]


COUNT_KEYS = ("verified", "refunded_no_verdict", "no_quorum", "in_progress", "unknown")


def chk_each_class_lands_in_one_outcome(tp, mp):
    o = outcomes(tp)
    assert o["verified"] == 2 + 4
    assert o["refunded_no_verdict"] == 5 + 7
    assert o["no_quorum"] == 3
    assert o["in_progress"] == 1 + 8
    assert o["unknown"] == 6
    assert o["sum"] == 36 == o["audits_opened"] and o["sum_ok"] is True and o["unmeasured_reason"] is None
    assert o["read_at_height"] == 77


def chk_the_groups_cover_the_eight_classes_once(tp, mp):
    from c3_gate import DISPUTED_CLASSES
    every = [c for group in tp.OUTCOME_CLASSES.values() for c in group]
    assert sorted(every) == sorted(set(DISPUTED_CLASSES) | {"deferred_no_jury", "unwound_after_deferral"})
    assert set(tp.OUTCOME_CLASSES) == set(COUNT_KEYS)


def chk_a_sum_that_differs_publishes_no_count(tp, mp):
    o = outcomes(tp, deferred={"job_ids": DEFERRED_8["job_ids"], "audits_opened": 37})
    assert o["sum"] == 36 and o["sum_ok"] is False and o["audits_opened"] == 37
    assert all(o[k] is None for k in COUNT_KEYS)
    assert o["unmeasured_reason"] == "the classes do not add up to audits_opened"
    o = outcomes(tp, deferred={"job_ids": DEFERRED_8["job_ids"], "audits_opened": 35})
    assert o["sum_ok"] is False and all(o[k] is None for k in COUNT_KEYS)


def chk_no_counter_no_count(tp, mp):
    o = outcomes(tp, deferred=None)
    assert o["audits_opened"] is None and o["sum_ok"] is None and o["sum"] is None
    assert all(o[k] is None for k in COUNT_KEYS)
    assert o["unmeasured_reason"] == "audits_opened unreadable"


def chk_a_chain_that_moved_publishes_no_count(tp, mp):
    o = outcomes(tp, chain_moved=True)           # the classes would add up, and the reads straddle a change
    assert o["sum_ok"] is None and all(o[k] is None for k in COUNT_KEYS)
    assert o["unmeasured_reason"] == "the chain moved during the read"
    o = outcomes(tp, chain_moved=None)
    assert o["sum_ok"] is None and all(o[k] is None for k in COUNT_KEYS)
    assert o["unmeasured_reason"] == "counter unread before the listing"


def chk_an_unread_origin_publishes_no_count(tp, mp):
    o = outcomes(tp, unwind_origin=None)
    assert o["sum_ok"] is None and all(o[k] is None for k in COUNT_KEYS)
    assert o["unmeasured_reason"] == "unwind origin unreadable"


def chk_an_empty_network_is_a_measured_zero(tp, mp):
    o = tp.build_proof([], {}, {}, 5, deferred={"job_ids": [], "audits_opened": 0})["audit_outcomes"]
    assert o["sum_ok"] is True and o["sum"] == 0
    assert all(o[k] == 0 for k in COUNT_KEYS)


# ---------------------------------------------------------------------------------------------------
# Checks on the Nakamoto coefficient and on an unread height.
# ---------------------------------------------------------------------------------------------------
def chk_nakamoto_counts_the_fewest_holders_above_half(tp, mp):
    f = tp.nakamoto
    assert f({"a": 5, "b": 3, "c": 2}, 5000) == 2
    assert f({"a": 6, "b": 2, "c": 2}, 5000) == 1
    assert f({"a": 5, "b": 5}, 5000) == 2                 # exactly half is not above half
    assert f({"a": 1, "b": 1, "c": 1, "d": 1}, 5000) == 3
    assert f({"a": 2, "b": 9, "c": 4, "d": 5}, 5000) == 2   # largest first, whatever the order given
    assert f({}, 5000) is None and f({"a": 0}, 5000) is None


def chk_the_coefficient_names_its_unit(tp, mp):
    miners = [{"id": "m1", "operator": "opA"}, {"id": "m2", "operator": "opA"}, {"id": "m3", "operator": "opB"}]
    jobs = ([{"id": f"j{i}", "miner_id": "m1"} for i in range(3)] + [{"id": f"k{i}", "miner_id": "m2"} for i in range(3)]
            + [{"id": f"l{i}", "miner_id": "m3"} for i in range(4)])
    commits = ([{"key": f"j{i}__verdict__m1", "model_id": ""} for i in range(3)]
               + [{"key": f"k{i}__verdict__m2", "model_id": ""} for i in range(3)]
               + [{"key": f"l{i}__verdict__m3", "model_id": ""} for i in range(4)]
               + [{"key": "j0", "model_id": "model-a"}])
    t = tp.transparency(jobs, miners, commits, None, 9)
    jm, jo = t["jobs_by_miner"], t["jobs_by_operator"]
    assert jm["nakamoto_unit"] == "miner ids" and jo["nakamoto_unit"] == "operator addresses"
    assert t["verdicts_by_judge"]["nakamoto_unit"] == "miner ids"
    assert t["verdicts_by_operator"]["nakamoto_unit"] == "operator addresses"
    assert jm["nakamoto"] == 2 and jo["nakamoto"] == 1, "merging miners under their operator lowers the figure"
    assert t["verdicts_by_operator"]["nakamoto"] == 1
    assert jo["nakamoto_over_bps"] == 5000 and jo["nakamoto_reason"] is None
    assert "nakamoto" not in t["requests_by_model"], "a model is not a holder"


def chk_a_group_of_unlisted_miners_is_no_address(tp, mp):
    jobs = [{"id": f"j{i}", "miner_id": f"gone{i % 3}"} for i in range(9)] + [{"id": "z", "miner_id": "m1"}]
    miners = [{"id": "m1", "operator": "opA"}]
    jo = tp.transparency(jobs, miners, None, None, 9)["jobs_by_operator"]
    assert jo["nakamoto"] is None and "no longer lists" in jo["nakamoto_reason"]
    # the same group, when it is not among the holders the majority needs, leaves the figure alone
    jobs2 = [{"id": f"j{i}", "miner_id": "m1"} for i in range(30)] + [{"id": f"g{i}", "miner_id": "gone"} for i in range(3)]
    jo2 = tp.transparency(jobs2, miners, None, None, 9)["jobs_by_operator"]
    assert jo2["nakamoto"] == 1 and jo2["nakamoto_reason"] is None


def chk_an_unread_height_is_null(tp, mp):
    jobs = [{"id": "j1", "state": PAID, "fee": 1, "slashes": []}]
    for unread in (0, None):
        p = tp.build_proof(jobs, {}, {}, unread, publish_origin=True)
        assert p["height"] is None and p["chain"]["height"] is None
        assert p["origin"]["read_at_height"] is None and p["transparency"]["read_at_height"] is None
        assert p["audit_outcomes"]["read_at_height"] is None
    p = tp.build_proof(jobs, {}, {}, 1234, publish_origin=True)
    assert p["height"] == 1234 and p["chain"]["height"] == 1234
    assert p["origin"]["read_at_height"] == 1234 and p["transparency"]["read_at_height"] == 1234
    assert p["audit_outcomes"]["read_at_height"] == 1234
    assert tp._known_height(True) is None and tp._known_height("7") == 7 and tp._known_height(-3) is None


def chk_an_unread_height_does_not_empty_the_timing(tp, mp):
    mp.setattr(tp, "_TIMING", {"height": 100, "done": {"x": 3}, "skipped": {"y"}})
    tp._read_audit_timing([], 0)
    assert tp._TIMING == {"height": 100, "done": {"x": 3}, "skipped": {"y"}}
    tp._read_audit_timing([], 100)
    assert tp._TIMING["done"] == {"x": 3}
    tp._read_audit_timing([], 50)                  # a lower height that was read is another chain
    assert tp._TIMING == {"height": 50, "done": {}, "skipped": set()}


def chk_a_day_without_figures_says_why(tp, mp):
    figures = {"seats_assigned": 0}

    def unreadable(*_):
        raise ValueError("a block is not readable")
    mp.setattr(tp.dc, "list_all", lambda *a, **k: [])
    mp.setattr(tp, "judge_snapshot", lambda *a: {"judges_present": 5, "quorum_required": 4})
    part = {"partition_ok": None}
    for read, last_24h, reason in (
            (lambda *_: figures, figures, None),
            (lambda *_: None, None, "the blocks of the last 24 hours are not all read yet"),
            (unreadable, None, "the audit events of the last 24 hours could not be read")):
        mp.setattr(tp, "read_window", read)
        health = tp._read_audit_health([], 9, None, part)
        assert (health["last_24h"], health["unmeasured_reason"]) == (last_24h, reason)


CHECKS = {name[4:]: fn for name, fn in sorted(globals().items()) if name.startswith("chk_")}


# ---------------------------------------------------------------------------------------------------
# Mutants: (id, text of the_proof.py to replace once, its replacement, checks that must then fail).
# ---------------------------------------------------------------------------------------------------
NL = chr(10)


def L(*rows):
    """Lines of source joined as the file has them."""
    return NL.join(rows)


MUTANTS = [
    ("day-not-read-yet-without-a-word", 'if health["last_24h"] is None:', "if False:",
     ["a_day_without_figures_says_why"]),
    # the listing of the commits
    ("answer-without-pagination-read-as-the-end", '    pg = d.get("pagination")\n', '    pg = d.get("pagination") or {}\n',
     ["malformed_rows_are_no_reading"]),
    ("page-key-not-escaped", 'q += "&pagination.key=" + urllib.parse.quote(key, safe="")',
     'q += "&pagination.key=" + key', ["the_page_key_is_escaped"]),
    ("page-key-not-sent", L("        d = _commit_query(key)",), L("        d = _commit_query(None)",),
     ["the_whole_listing_is_read_by_page_key"]),
    ("first-page-only", L("        if not key:", "            return rows"), "        return rows",
     ["the_whole_listing_is_read_by_page_key"]),
    ("failed-page-read-as-the-end",
     L('            sys.stderr.write("[the-proof] list-commit: unreadable, no commit figure this build' + chr(92) + 'n")',
       "            return None"), "            return rows", ["a_failed_page_gives_no_list"]),
    ("repeated-commit-accepted", "if len(seen) != len(rows):", "if False:",
     ["a_commit_that_comes_back_is_no_reading"]),
    ("cut-listing-accepted",
     L('incomplete read, refusing' + chr(92) + 'n")', "    return None"),
     L('incomplete read, refusing' + chr(92) + 'n")', "    return rows"), ["a_listing_beyond_the_bound_is_refused"]),
    ("empty-key-accepted", "if not isinstance(key, str) or not key or not isinstance(model, str):",
     "if not isinstance(model, str):", ["malformed_rows_are_no_reading"]),
    ("count-accepts-negative", "return raw if raw >= 0 else None", "return raw", ["counts_are_whole_numbers"]),
    ("count-accepts-bool",
     L("    if isinstance(raw, bool):", "        return None", "    if isinstance(raw, int):"),
     "    if isinstance(raw, int):", ["counts_are_whole_numbers"]),
    # outcomes
    ("adjudicated-not-verified", '"verified": ("resolved_by_quorum", "resolved_by_adjudication"),',
     '"verified": ("resolved_by_quorum",),',
     ["each_class_lands_in_one_outcome", "the_groups_cover_the_eight_classes_once"]),
    ("deferral-unwind-not-refunded",
     '"refunded_no_verdict": ("resolved_unwound", "unwound_after_deferral"),',
     '"refunded_no_verdict": ("resolved_unwound",),',
     ["each_class_lands_in_one_outcome", "the_groups_cover_the_eight_classes_once"]),
    ("deferred-not-in-progress", '"in_progress": ("audit_pending", "deferred_no_jury"),',
     '"in_progress": ("audit_pending",),',
     ["each_class_lands_in_one_outcome", "the_groups_cover_the_eight_classes_once"]),
    ("unmarked-in-no-group", '"unknown": ("resolved_unmarked",),', '"unknown": (),',
     ["each_class_lands_in_one_outcome", "the_groups_cover_the_eight_classes_once"]),
    ("unmarked-counted-verified", '"verified": ("resolved_by_quorum", "resolved_by_adjudication"),',
     '"verified": ("resolved_by_quorum", "resolved_by_adjudication", "resolved_unmarked"),',
     ["each_class_lands_in_one_outcome", "the_groups_cover_the_eight_classes_once"]),
    ("sum-never-checked", 'out["sum_ok"] = out["sum"] == part["audits_opened"]', 'out["sum_ok"] = True',
     ["a_sum_that_differs_publishes_no_count"]),
    ("counts-published-despite-the-sum",
     L('    if out["sum_ok"]:', "        out.update(counts)"), L("    if True:", "        out.update(counts)"),
     ["a_sum_that_differs_publishes_no_count"]),
    ("moved-chain-ignored",
     'if part["audits_opened"] is None or part["partition_unmeasured_reason"] is not None:',
     'if part["audits_opened"] is None:',
     ["a_chain_that_moved_publishes_no_count", "an_unread_origin_publishes_no_count"]),
    ("missing-counter-read-as-zero", '"audits_opened": part["audits_opened"],' + NL + "           **dict.fromkeys",
     '"audits_opened": part["audits_opened"] or 0,' + NL + "           **dict.fromkeys",
     ["no_counter_no_count"]),
    ("outcomes-read-at-height-zero", '"audit_outcomes": audit_outcomes(part, height if jobs_height is None else jobs_height),',
     '"audit_outcomes": audit_outcomes(part, 0),', ["each_class_lands_in_one_outcome"]),
    # Nakamoto and heights
    ("nakamoto-half-counts", "if held * 10000 > over_bps * whole:", "if held * 10000 >= over_bps * whole:",
     ["nakamoto_counts_the_fewest_holders_above_half"]),
    ("nakamoto-smallest-first", "for n, v in enumerate(sorted(counter.values(), reverse=True), 1):",
     "for n, v in enumerate(sorted(counter.values()), 1):", ["nakamoto_counts_the_fewest_holders_above_half"]),
    ("operator-unit-wrong", '_concentration(ops, top, "operator addresses", grouped=unreg)',
     '_concentration(ops, top, "miner ids", grouped=unreg)', ["the_coefficient_names_its_unit"]),
    ("operators-not-merged", "ops[op] = ops.get(op, 0) + n", "ops[mid] = ops.get(mid, 0) + n",
     ["the_coefficient_names_its_unit"]),
    ("grouped-bucket-trusted",
     "if k is not None and grouped is not None and grouped in [key for key, _ in ranked[:k]]:", "if False:",
     ["a_group_of_unlisted_miners_is_no_address"]),
    ("grouped-bucket-always-null",
     "if k is not None and grouped is not None and grouped in [key for key, _ in ranked[:k]]:",
     "if k is not None and grouped is not None:", ["a_group_of_unlisted_miners_is_no_address"]),
    ("model-gets-a-coefficient", 'out["requests_by_model"] = _concentration(models, top)',
     'out["requests_by_model"] = _concentration(models, top, "model ids")', ["the_coefficient_names_its_unit"]),
    ("height-zero-published", L("    n = int(h)", "    return n if n > 0 else None"),
     L("    n = int(h)", "    return n"), ["an_unread_height_is_null"]),
    ("chain-height-defaults-to-zero",
     L('        "height": _known_height(height),', '        "last_block_epoch"'),
     L('        "height": int(height or 0),', '        "last_block_epoch"'), ["an_unread_height_is_null"]),
    ("top-height-defaults-to-zero",
     L('        "height": _known_height(height),', "        # The pair (height, age) lives here together."),
     L('        "height": int(height or 0),', "        # The pair (height, age) lives here together."), ["an_unread_height_is_null"]),
    ("origin-height-defaults-to-zero", 'out.update(read_at_height=_known_height(height), total=len(jobs))',
     'out.update(read_at_height=int(height or 0), total=len(jobs))', ["an_unread_height_is_null"]),
    ("timing-cleared-by-unread-height",
     L("    if _known_height(height) is not None:", '        if height < _TIMING["height"]:'),
     L("    if True:", '        if height < _TIMING["height"]:'), ["an_unread_height_does_not_empty_the_timing"]),
]


def _load(name):
    return importlib.import_module(name)


@pytest.fixture()
def tp():
    return _load("the_proof")


@pytest.mark.parametrize("name", sorted(CHECKS))
def test_check_passes_on_the_shipped_module(name, tp, monkeypatch):
    CHECKS[name](tp, monkeypatch)


def _mutant_module(tmp_path, tag, old, new):
    text = SOURCE.read_bytes().decode("utf-8")
    assert text.count(old) == 1, f"mutant {tag}: the text to replace occurs {text.count(old)} times in the_proof.py"
    path = tmp_path / "the_proof.py"
    path.write_bytes(text.replace(old, new).encode("utf-8"))
    spec = importlib.util.spec_from_file_location("the_proof_mutant_" + tag.replace("-", "_"), path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


@pytest.mark.parametrize("tag,old,new,must_fail", MUTANTS, ids=[m[0] for m in MUTANTS])
def test_a_deliberate_fault_is_caught(tag, old, new, must_fail, tmp_path, monkeypatch):
    for name in must_fail:
        assert name in CHECKS, f"mutant {tag} names a check that does not exist: {name}"
    mod = _mutant_module(tmp_path, tag, old, new)
    survived = []
    for name in must_fail:
        try:
            CHECKS[name](mod, monkeypatch)
        except Exception:                      # a failed assertion or a crash: the fault changed the behaviour
            pass
        else:
            survived.append(name)
        finally:
            monkeypatch.undo()
    assert not survived, f"mutant {tag} survived the checks {survived}"

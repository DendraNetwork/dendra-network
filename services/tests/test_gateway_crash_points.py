"""Exercise the shipped quota save at each boundary, then load it twice."""
import copy
import json
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import gateway as gateway


class Crash(BaseException):
    pass


def fresh():
    return {'day': gateway.datetime.date.today().isoformat(), 'glob': 0, 'ip': {}, 'open': {}}


@pytest.fixture
def quota(monkeypatch, tmp_path):
    monkeypatch.setattr(gateway, 'QUOTA_FILE', str(tmp_path / 'quota.json'))
    monkeypatch.setattr(gateway, '_QUOTA', fresh())
    return gateway


@pytest.mark.parametrize('point', ['before_write', 'after_write', 'before_replace', 'after_replace'])
def test_uncapped_settlement_crash_closes_or_restores_usage(quota, monkeypatch, point):
    assert quota.quota_reserve('client', 10, False)[0]
    dump, replace = json.dump, quota.os.replace

    def write(*args, **kwargs):
        if point == 'before_write':
            raise Crash()
        dump(*args, **kwargs)
        if point == 'after_write':
            raise Crash()

    def swap(*args):
        if point == 'before_replace':
            raise Crash()
        replace(*args)
        if point == 'after_replace':
            raise Crash()

    with monkeypatch.context() as crash:
        crash.setattr(json, 'dump', write)
        crash.setattr(quota.os, 'replace', swap)
        with pytest.raises(Crash):
            quota.quota_settle('client', 10, 30, False)
    for _ in range(2):
        monkeypatch.setattr(quota, '_QUOTA', fresh())
        quota._quota_load()
        quota._quota_roll()
        assert quota._QUOTA['glob'] >= 30
        assert quota._QUOTA['ip'][quota.client_key('client')] >= 30
        if point != 'after_replace':
            assert not quota.quota_reserve('other', 1, False)[0]
        else:
            assert quota._QUOTA['glob'] == 30
            assert quota._QUOTA['open'] == {}


@pytest.mark.parametrize('point', ['before_write', 'after_write', 'before_replace', 'after_replace'])
def test_reservation_crash_never_loses_an_authorized_job(quota, monkeypatch, point):
    assert quota._quota_save()
    dump, replace = json.dump, quota.os.replace
    authorized = []

    def write(*args, **kwargs):
        if point == 'before_write':
            raise Crash()
        dump(*args, **kwargs)
        if point == 'after_write':
            raise Crash()

    def swap(*args):
        if point == 'before_replace':
            raise Crash()
        replace(*args)
        if point == 'after_replace':
            raise Crash()

    with monkeypatch.context() as crash:
        crash.setattr(json, 'dump', write)
        crash.setattr(quota.os, 'replace', swap)
        with pytest.raises(Crash):
            if quota.quota_reserve('client', 10, False)[0]:
                authorized.append(True)
    assert authorized == []
    monkeypatch.setattr(quota, '_QUOTA', fresh())
    quota._quota_load()
    if point == 'after_replace':
        assert quota._QUOTA['glob'] >= quota.FREE_TOK_DAY
    else:
        assert quota._QUOTA == fresh()


def test_failed_settlement_followed_by_another_save_keeps_both_charges(quota, monkeypatch):
    client, other = quota.client_key('client'), quota.client_key('other')
    assert quota.quota_reserve(client, 10, False)[0]
    with monkeypatch.context() as failed:
        failed.setattr(quota.os, 'replace', lambda *a: (_ for _ in ()).throw(OSError('disk full')))
        quota.quota_settle(client, 10, 30, False)
    assert quota.quota_reserve(other, 20, True)[0]
    expected = copy.deepcopy(quota._QUOTA)
    monkeypatch.setattr(quota, '_QUOTA', fresh())
    quota._quota_load()
    assert quota._QUOTA == expected
    assert quota._QUOTA['glob'] == 50

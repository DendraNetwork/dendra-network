"""A readable JSON value can still be an unreadable counter record."""
import json
import os
import stat
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))


@pytest.mark.parametrize('stored', [
    {}, {'glob': 1, 'ip': {}}, {'day': '<current-day>', 'ip': {}},
    {'day': '<current-day>', 'glob': 1}, {'day': '<current-day>', 'glob': -1, 'ip': {}},
    {'day': '<current-day>', 'glob': True, 'ip': {}},
    {'day': '<current-day>', 'glob': 1, 'ip': {'client': -1}},
    {'day': '2026-13-01', 'glob': 1, 'ip': {}},
    {'day': 'today', 'glob': 1, 'ip': {}},
    {'day': '2026-1-5', 'glob': 1, 'ip': {}},
])
def test_gateway_rejects_incomplete_or_invalid_counters(monkeypatch, tmp_path, stored):
    import gateway as gw
    if stored.get('day') == '<current-day>':
        stored = dict(stored, day=gw.datetime.date.today().isoformat())
    path = tmp_path / 'quota.json'
    path.write_text(json.dumps(stored), encoding='utf8')
    monkeypatch.setattr(gw, 'QUOTA_FILE', str(path))
    monkeypatch.setattr(gw, '_QUOTA', {'day': '', 'glob': 0, 'ip': {}, 'open': {}})
    gw._quota_load()
    assert gw._QUOTA['day'] == gw.datetime.date.today().isoformat()
    assert gw._QUOTA['glob'] >= gw.FREE_TOK_DAY
    assert not gw.quota_reserve('client', 1, True)[0]


@pytest.mark.parametrize('stored', [
    {}, [], {'addr_last': {}, 'ip_hits': {}},
    {'addr_last': {'client': 'bad'}, 'ip_hits': {}, 'global_hits': []},
    {'addr_last': {}, 'ip_hits': {'client': 'bad'}, 'global_hits': []},
    {'addr_last': {}, 'ip_hits': {}, 'global_hits': ['bad']},
    {'addr_last': {}, 'ip_hits': {}, 'global_hits': [float('nan')]},
    {'addr_last': {'client': float('inf')}, 'ip_hits': {}, 'global_hits': []},
    {'addr_last': {}, 'ip_hits': {'client': [float('inf')]}, 'global_hits': []},
    {'addr_last': {}, 'ip_hits': {}, 'global_hits': [float('inf')]},
    {'addr_last': {'client': True}, 'ip_hits': {}, 'global_hits': []},
    {'addr_last': {}, 'ip_hits': {'client': [True]}, 'global_hits': []},
    {'addr_last': {}, 'ip_hits': {}, 'global_hits': [True]},
])
def test_faucet_rejects_incomplete_or_invalid_counters(monkeypatch, tmp_path, stored):
    import faucet as faucet
    path = tmp_path / 'state.json'
    path.write_text(json.dumps(stored), encoding='utf8')
    monkeypatch.setattr(faucet, 'STATE_FILE', str(path))
    monkeypatch.setattr(faucet, '_addr_last', {})
    monkeypatch.setattr(faucet, '_ip_hits', {})
    monkeypatch.setattr(faucet, '_global_hits', [])
    faucet._load_state()
    assert not faucet._rate_ok('address', 'client')[0]
    assert path.read_text(encoding='utf8') == json.dumps(stored)


@pytest.mark.parametrize('service', ['journal', 'capacity'])
def test_state_is_flushed_before_replacement(monkeypatch, tmp_path, service):
    import capacity_server as capacity
    import miner as miner
    monkeypatch.setattr(miner, '_STATUS', {})
    target = tmp_path / 'capacity.json' if service == 'capacity' else tmp_path / miner._JOURNAL
    if service == 'capacity':
        monkeypatch.setattr(capacity, 'DB', target)
        save = lambda: capacity._save({'client': {'ts': 1}})
    else:
        save = lambda: miner._journal_commitment(tmp_path, 'job', 'commit', 'proof')
    synced = []
    original = os.fsync

    def sync(fd):
        # The flushed bytes must already be visible before the rename publishes them.
        if stat.S_ISREG(os.fstat(fd).st_mode):
            synced.append(json.loads(target.with_suffix('.tmp').read_text(encoding='utf8')))
        original(fd)

    monkeypatch.setattr(os, 'fsync', sync)
    save()
    assert synced
    assert target.is_file()


@pytest.mark.parametrize('service', ['journal', 'capacity'])
def test_failed_sync_does_not_publish_state(monkeypatch, tmp_path, service):
    import capacity_server as capacity
    import miner as miner
    monkeypatch.setattr(miner, '_STATUS', {})
    target = tmp_path / 'capacity.json' if service == 'capacity' else tmp_path / miner._JOURNAL
    target.write_text('{}', encoding='utf8')
    if service == 'capacity':
        monkeypatch.setattr(capacity, 'DB', target)
        save = lambda: capacity._save({'client': {'ts': 1}})
    else:
        save = lambda: miner._journal_commitment(tmp_path, 'job', 'commit', 'proof')
    monkeypatch.setattr(os, 'fsync', lambda fd: (_ for _ in ()).throw(OSError('sync failed')))
    with pytest.raises(OSError, match='sync failed'):
        save()
    assert target.read_text(encoding='utf8') == '{}'


@pytest.mark.skipif(os.name == 'nt', reason='directory fsync requires Unix')
@pytest.mark.parametrize('service', ['gateway', 'faucet', 'journal', 'capacity'])
def test_replacement_syncs_its_parent_before_success(monkeypatch, tmp_path, service):
    import capacity_server as capacity
    import gateway as gateway
    import faucet as faucet
    import miner as miner
    target = tmp_path / 'state.json'
    monkeypatch.setattr(gateway, 'QUOTA_FILE', str(target))
    monkeypatch.setattr(gateway, '_QUOTA', {'day': '2026-11-03', 'glob': 0, 'ip': {}, 'open': {}})
    monkeypatch.setattr(faucet, 'STATE_FILE', str(target))
    monkeypatch.setattr(faucet, '_addr_last', {})
    monkeypatch.setattr(faucet, '_ip_hits', {})
    monkeypatch.setattr(faucet, '_global_hits', [])
    monkeypatch.setattr(capacity, 'DB', target)
    monkeypatch.setattr(miner, '_STATUS', {})
    saves = {'gateway': gateway._quota_save, 'faucet': faucet._save_state,
             'journal': lambda: miner._journal_commitment(tmp_path, 'job', 'commit', 'proof'),
             'capacity': lambda: capacity._save({})}
    events = []
    replace, sync = os.replace, os.fsync

    def swap(src, dst):
        replace(src, dst)
        events.append('replace')

    def fsync(fd):
        events.append('directory' if stat.S_ISDIR(os.fstat(fd).st_mode) else 'file')
        sync(fd)

    monkeypatch.setattr(os, 'replace', swap)
    monkeypatch.setattr(os, 'fsync', fsync)
    saves[service]()
    assert events == ['file', 'replace', 'directory']

"""Failed verdict reads must not become immutable partial measurements."""
import importlib
import json
import sys
from pathlib import Path
from types import ModuleType, SimpleNamespace

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))


@pytest.fixture
def exporter(monkeypatch):
    fake = ModuleType('prometheus_client')

    class Gauge:
        def __init__(self, *a, **k):
            self.values = []

        def labels(self, **k):
            return self

        def set(self, value):
            self.values.append(value)

        def clear(self):
            pass

    fake.Gauge = Gauge
    fake.start_http_server = lambda *a, **k: None
    monkeypatch.setitem(sys.modules, 'prometheus_client', fake)
    previous = sys.modules.pop('exporter', None)
    mod = importlib.import_module('exporter')
    yield mod
    sys.modules.pop('exporter', None)
    if previous is not None:
        sys.modules['exporter'] = previous


MINERS = ['primary', 'first', 'second', 'third', 'fourth']
JOBS = [{'id': 'j', 'state': 'open+paid+disputed+resolved', 'miner_id': 'primary'}]


def _module(reader, exporter):
    if reader == 'exporter':
        return exporter
    import points_indexer
    return points_indexer


def _read(reader, exporter):
    if reader == 'exporter':
        return exporter._verdicts_of('j', MINERS)
    points = _module(reader, exporter)
    result = points._fetch_verdicts(JOBS, [{'id': mid} for mid in MINERS])
    return result.get('j', {}), None


def _wire(monkeypatch, module, commits):
    seen = []

    def query(cmd, **kwargs):
        assert cmd[4].startswith('j__verdict__')
        mid = cmd[4].removeprefix('j__verdict__')
        seen.append(mid)
        if mid not in commits:
            return SimpleNamespace(returncode=1, stdout='',
                                   stderr='rpc error: code = NotFound desc = not found')
        return SimpleNamespace(returncode=0, stdout=json.dumps({'commit': commits[mid]}), stderr='')

    monkeypatch.setattr(module.subprocess, 'run', query)
    return seen


@pytest.mark.parametrize('reader', ['points', 'exporter'])
def test_readers_count_two_jurors_among_registered_miners(exporter, monkeypatch, reader):
    seen = _wire(monkeypatch, _module(reader, exporter), {
        'first': {'result_commit': '1', 'model_id': 'model-one'},
        'second': {'result_commit': '0', 'model_id': 'model-zero'},
    })
    votes, models = _read(reader, exporter)
    assert votes == {'first': '1', 'second': '0'}
    assert seen == (MINERS[1:] if reader == 'points' else MINERS)
    if reader == 'exporter':
        assert models == {'model-one', 'model-zero'}


@pytest.mark.parametrize('reader', ['points', 'exporter'])
def test_readers_skip_non_votes_and_keep_other_jurors(exporter, monkeypatch, reader):
    seen = _wire(monkeypatch, _module(reader, exporter), {
        'first': {'result_commit': 'x', 'model_id': 'ignored'},
        'second': {},
        'third': {'result_commit': '1', 'model_id': 'counted'},
    })
    votes, models = _read(reader, exporter)
    assert votes == {'third': '1'}
    assert seen == (MINERS[1:] if reader == 'points' else MINERS)
    if reader == 'exporter':
        assert models == {'counted'}


@pytest.mark.parametrize('reader', ['points', 'exporter'])
@pytest.mark.parametrize('body', ['', 'not JSON', '{}', '{"commit":null}', '[]', 'null'])
def test_readers_reject_success_without_commit_object(exporter, monkeypatch, reader, body):
    module = _module(reader, exporter)
    monkeypatch.setattr(module.subprocess, 'run', lambda *a, **k: SimpleNamespace(
        returncode=0, stdout=body, stderr=''))
    error = module.Unmeasured if reader == 'points' else ValueError
    with pytest.raises(error):
        _read(reader, exporter)


@pytest.mark.parametrize('reader', ['points', 'exporter'])
@pytest.mark.parametrize('code,status', [(1, 'Unavailable'), (2, 'NotFound')])
def test_readers_reject_other_failed_commands(exporter, monkeypatch, reader, code, status):
    module = _module(reader, exporter)
    monkeypatch.setattr(module.subprocess, 'run', lambda *a, **k: SimpleNamespace(
        returncode=code, stdout='{"commit":{"result_commit":"1"}}',
        stderr=f'rpc error: code = {status} desc = query failed'))
    error = module.Unmeasured if reader == 'points' else ValueError
    with pytest.raises(error):
        _read(reader, exporter)


def test_exporter_retries_complete_verdicts_after_failed_read(exporter, monkeypatch):
    healthy = False

    def query(cmd, **kwargs):
        if cmd[4].endswith('__second') and not healthy:
            return SimpleNamespace(returncode=1, stdout='', stderr='rpc error: code = Unavailable')
        return SimpleNamespace(returncode=0, stdout=json.dumps({
            'commit': {'result_commit': '1', 'model_id': cmd[4]}}), stderr='')

    monkeypatch.setattr(exporter.subprocess, 'run', query)
    jobs = [{'id': 'j', 'state': 'open+paid+disputed+resolved'}]
    exporter._refresh_launch(jobs, ['first', 'second'])
    assert 'j' not in exporter._L_VERDICT_CACHE
    assert exporter.g_l_models.values == []
    healthy = True
    exporter._refresh_launch(jobs, ['first', 'second'])
    assert exporter._L_VERDICT_CACHE['j']['votes'] == {'first': '1', 'second': '1'}
    assert exporter.g_l_models.values == [2]

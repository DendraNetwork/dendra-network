import ast
import concurrent.futures
import http.client
import inspect
import json
import textwrap
import threading
from types import SimpleNamespace

from test_dendra_app import app, call, session_cookie, session_headers


def request(A, method, path, body=None, headers=None):
    conn = http.client.HTTPConnection('127.0.0.1', A.APP.port, timeout=5)
    try:
        conn.request(method, path, body=body, headers=headers or {})
        response = conn.getresponse()
        data = response.read()
        return response.status, dict(response.getheaders()), data
    finally:
        conn.close()


def test_cross_site_and_rebinding_cannot_read_or_act(app, monkeypatch):
    A, _ = app
    calls = []
    monkeypatch.setattr(A, 'compose', lambda *a, **kw: calls.append(a) or (0, ''))
    host = f'127.0.0.1:{A.APP.port}'
    status, headers, _ = request(A, 'OPTIONS', '/api/start', headers={'Host': host, 'Origin': 'https://attacker.invalid', 'Access-Control-Request-Method': 'POST', 'Access-Control-Request-Headers': 'x-dendra-app'})
    assert status >= 400 and 'Access-Control-Allow-Origin' not in headers
    assert request(A, 'GET', '/api/overview', headers={'Host': host, 'Origin': 'https://attacker.invalid'})[0] == 401
    assert request(A, 'POST', '/api/start', body='{}', headers={'Host': host, 'Origin': 'https://attacker.invalid', 'Content-Type': 'text/plain'})[0] == 401
    assert request(A, 'GET', '/api/overview', headers={'Host': f'attacker.invalid:{A.APP.port}', 'Cookie': session_cookie(A)})[0] == 403
    assert not calls


def test_slot_and_address_injection_are_rejected_before_commands(app, monkeypatch):
    A, _ = app
    calls = []
    monkeypatch.setattr(A, 'compose', lambda *a, **kw: calls.append(a) or (0, ''))
    monkeypatch.setattr(A, 'miner_exec', lambda *a, **kw: calls.append(a) or (0, ''))
    for value in ('../0', '0;touch /tmp/no', '--help', '0/../../x'):
        assert call(A, '/api/start', {'slot': value})[0] == 400
    assert call(A, '/api/payout', {'address': 'dendra1abc;touch x'})[0] == 400
    assert not calls


def test_handoff_token_is_single_use_under_race(app):
    A, _ = app
    A.APP.once = 'A' * 43
    host = f'127.0.0.1:{A.APP.port}'
    def attempt():
        return request(A, 'POST', '/handoff', body='t=' + 'A' * 43, headers={'Host': host, 'Content-Type': 'application/x-www-form-urlencoded'})[0]
    with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
        assert sorted(pool.map(lambda _: attempt(), range(2))) == [200, 401]


def test_conflicting_container_actions_do_not_overlap(app, monkeypatch):
    A, _ = app
    entered, release = threading.Event(), threading.Event()
    calls = []
    def compose(*args, **kwargs):
        calls.append(args)
        if len(calls) == 1:
            entered.set()
            release.wait(5)
        return 0, ''
    monkeypatch.setattr(A, 'compose', compose)
    with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
        first = pool.submit(call, A, '/api/start', {})
        assert entered.wait(3)
        try:
            # Restart, not Stop: Stop interrupts the action instead of waiting (R74, test_dendra_app_stop_and_code.py)
            second = pool.submit(call, A, '/api/restart', {}).result(timeout=3)
        finally:
            release.set()
        assert first.result(timeout=3)[0] == 200
    assert second[0] == 409
    assert len(calls) == 1


def test_recovery_confirmation_cannot_run_twice(app, monkeypatch):
    A, _ = app
    entered, release = threading.Event(), threading.Event()
    words = ['word'] * 12
    A.APP.challenge = (0, 'address', [1, 2, 3])
    monkeypatch.setattr(A, 'recovery_phrase', lambda: {'present': True, 'address': 'address', 'words': words})
    monkeypatch.setattr(A, 'settings', lambda: {})
    calls = []
    def save(value):
        calls.append('save')
        if len(calls) == 1:
            entered.set()
            release.wait(5)
    monkeypatch.setattr(A, 'save_settings', save)
    monkeypatch.setattr(A, 'forget_recovery', lambda address: (True, ''))
    body = {'words': {'1': 'word', '2': 'word', '3': 'word'}}
    with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
        first = pool.submit(call, A, '/api/recovery/confirm', body)
        assert entered.wait(3)
        try:
            second = pool.submit(call, A, '/api/recovery/confirm', body).result(timeout=3)
        finally:
            release.set()
        assert first.result(timeout=3)[0] == 200
    assert second[0] == 409
    assert calls == ['save']


def test_unauthenticated_local_client_cannot_read_the_recovery_phrase(app, monkeypatch):
    A, _ = app
    calls = []
    monkeypatch.setattr(A, 'recovery_phrase', lambda: calls.append(True) or {'present': True, 'address': 'example', 'words': ['sample'] * 12})
    assert call(A, '/api/recovery', token=False)[0] == 401
    assert call(A, '/api/recovery', token='wrong')[0] == 401
    assert calls == []
    status, data = call(A, '/api/recovery')
    assert status == 200 and data['words'] == ['sample'] * 12
    assert calls == [True]


def test_session_token_is_not_echoed_by_refusals_or_in_logs(app, capsys):
    A, _ = app
    host = f'127.0.0.1:{A.APP.port}'
    status, headers, body = request(A, 'GET', '/api/overview', headers={'Host': host, 'Cookie': session_cookie(A, 'incorrect')})
    assert status == 401 and A.APP.token.encode() not in body
    assert headers['Cache-Control'] == 'no-store'
    assert A.APP.token not in capsys.readouterr().out
    assert A.APP.token not in capsys.readouterr().err
    assert len(A.APP.token) == 43


def test_a_non_ascii_token_header_is_refused_with_401(app, capsys):
    A, _ = app
    host = f'127.0.0.1:{A.APP.port}'
    status, _, body = request(A, 'GET', '/api/overview', headers={'Host': host, 'Cookie': session_cookie(A, '\xe9\xe9')})
    assert status == 401 and body == b'{"error": "token"}'
    assert request(A, 'POST', '/api/stop', body='{}', headers={'Host': host, 'Cookie': session_cookie(A, '\xe9')})[0] == 401
    # the confirmation code's header is compared as bytes too: a wrong code, never a crash
    assert call(A, '/api/recovery', code='\xe9\xe9')[0] == 403
    assert 'Traceback' not in capsys.readouterr().err


def test_a_content_length_that_is_not_a_number_is_a_400(app, monkeypatch, capsys):
    A, _ = app
    calls = []
    monkeypatch.setattr(A, 'compose', lambda *a, **kw: calls.append(a) or (0, ''))
    host = f'127.0.0.1:{A.APP.port}'
    for bad in ('abc', '-1', '65537', '\xb2'):
        status, _, body = request(A, 'POST', '/api/stop', headers=dict({'Host': host, 'Content-Length': bad},
                                                                       **session_headers(A)))
        assert status == 400 and b'Content-Length' in body and calls == [], (bad, status, body)
    # a body that is not a JSON object is a 400 too, before any command (sent as JSON, as the page sends it: any
    # other Content-Type is a 415, test_dendra_app_stop_and_code.py)
    for raw in ('not json', '[1]'):
        status, _, body = request(A, 'POST', '/api/start', body=raw, headers=dict({'Host': host, 'Content-Type': 'application/json'},
                                                                                 **session_headers(A)))
        assert status == 400 and calls == [], (raw, status, body)
    # the handoff's own length check: not a number is a 400, an empty body a 401 (no token)
    form = {'Host': host, 'Content-Type': 'application/x-www-form-urlencoded'}
    assert request(A, 'POST', '/handoff', headers=dict(form, **{'Content-Length': 'x'}))[0] == 400
    assert request(A, 'POST', '/handoff', body='', headers=form)[0] == 401
    assert 'Traceback' not in capsys.readouterr().err


def test_the_page_runs_only_its_own_script_and_cannot_be_framed(app):
    import base64
    import hashlib
    import os
    A, _ = app
    host = f'127.0.0.1:{A.APP.port}'
    status, headers, page = request(A, 'GET', '/', headers={'Host': host})
    csp = headers['Content-Security-Policy']
    with open(os.path.join(os.path.dirname(A.__file__), 'ui', 'index.html'), 'rb') as f:
        shipped = f.read()
    script = shipped[shipped.index(b'<script>') + 8:shipped.rindex(b'</script>')]
    digest = base64.b64encode(hashlib.sha256(script).digest()).decode()
    assert status == 200 and page == shipped
    assert f"script-src 'sha256-{digest}';" in csp, csp
    assert "default-src 'none'" in csp and "frame-ancestors 'none'" in csp and "connect-src 'self'" in csp
    assert 'unsafe-inline' not in csp.split('script-src')[1].split(';')[0]
    # the API's answers are JSON: no page policy is needed there
    assert 'Content-Security-Policy' not in request(A, 'GET', '/api/overview', headers={'Host': host})[1]


def test_the_refusal_names_the_action_that_runs(app, monkeypatch):
    A, _ = app
    entered, release = threading.Event(), threading.Event()

    def compose(*args, **kwargs):
        entered.set()
        release.wait(5)
        return 0, ''
    monkeypatch.setattr(A, 'compose', compose)
    with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
        first = pool.submit(call, A, '/api/start', {})
        assert entered.wait(3)
        try:
            second = pool.submit(call, A, '/api/restart', {}).result(timeout=3)
        finally:
            release.set()
        first.result(timeout=3)
    assert second[0] == 409 and second[1]['running'] == '/api/start'
    assert 'another action is already running (Start, started' in second[1]['error'], second


def test_another_copy_of_the_application_on_the_kit_holds_the_actions_back(app, monkeypatch, tmp_path):
    """A second process holds the kit's action lock as dendra_app.py::kit_action_lock takes it (the reviewers'
    case: one copy started from Windows, one from Linux). This copy refuses, names the action, and runs no
    compose; once the other process ends, it acts."""
    import os
    import subprocess
    import sys
    A, _ = app
    calls = []
    monkeypatch.setattr(A, 'compose', lambda *a, **kw: calls.append(a) or (0, ''))
    lock = A.action_lock_path()
    os.makedirs(os.path.dirname(lock), exist_ok=True)
    holder = subprocess.Popen([sys.executable, '-c', (
        'import fcntl, json, os, sys, time\n'
        'fd = os.open(sys.argv[1], os.O_RDWR | os.O_CREAT, 0o600)\n'
        'fcntl.flock(fd, fcntl.LOCK_EX)\n'
        'os.ftruncate(fd, 0)\n'
        'os.write(fd, json.dumps({"path": "/api/judge", "since": int(time.time()) - 120}).encode())\n'
        'print("held", flush=True)\n'
        'sys.stdin.read()\n'), lock], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    try:
        assert holder.stdout.readline().strip() == 'held'
        status, body = call(A, '/api/start', {})
        assert status == 409 and body['running'] == '/api/judge', body
        assert 'the Judge switch, started 2 min ago, in another copy of this application' in body['error'], body
        assert calls == []
    finally:
        holder.stdin.close()
        holder.wait(10)
    status, body = call(A, '/api/stop', {})
    assert status == 200 and len(calls) == 1


def test_both_session_halves_replay_until_the_application_stops(app):
    A, _ = app
    host = f'127.0.0.1:{A.APP.port}'
    headers = dict({'Host': host}, **session_headers(A))
    assert request(A, 'GET', '/api/overview', headers=headers)[0] == 200
    assert request(A, 'GET', '/api/overview', headers=headers)[0] == 200


def test_restart_rejects_the_previous_session_pair(app, monkeypatch):
    A, _ = app
    host = f'127.0.0.1:{A.APP.port}'
    old = session_headers(A)
    assert request(A, 'GET', '/api/overview', headers=dict(old, Host=host))[0] == 200
    effects = []
    monkeypatch.setattr(A, 'compose', lambda *a, **kw: effects.append(a) or (0, ''))
    A.APP = A.App(A.APP.port)
    # Check each new half through the handler too: retaining just one old half must fail.
    pairs = [old,
             dict(session_headers(A), Cookie=old['Cookie']),
             dict(session_headers(A), **{A.SESSION_HEADER: old[A.SESSION_HEADER]})]
    for pair in pairs:
        headers = dict(pair, Host=host)
        assert request(A, 'GET', '/api/overview', headers=headers)[0] == 401
        assert request(A, 'POST', '/api/start', body='{}',
                       headers=dict(headers, **{'Content-Type': 'application/json'}))[0] == 401
    assert effects == []


def test_session_metadata_cannot_replace_either_credential(app, monkeypatch):
    A, _ = app
    effects = []
    monkeypatch.setattr(A.Handler, '_overview', lambda *a: (effects.append('read') or 200, {}))
    monkeypatch.setattr(A, 'compose', lambda *a, **kw: effects.append('compose') or (0, ''))
    host = f'127.0.0.1:{A.APP.port}'
    valid = dict(session_headers(A), Host=host, Origin='http://' + host,
                 **{'Sec-Fetch-Site': 'same-origin', 'Content-Type': 'application/json'})
    for name, value in (('Cookie', None), ('Cookie', session_cookie(A, 'wrong')),
                        (A.SESSION_HEADER, None), (A.SESSION_HEADER, 'wrong')):
        headers = dict(valid)
        if value is None:
            del headers[name]
        else:
            headers[name] = value
        assert request(A, 'GET', '/api/overview', headers=headers)[0] == 401
        assert request(A, 'POST', '/api/start', body='{}', headers=headers)[0] == 401
    assert effects == []


def test_current_session_header_gets_no_cors_preflight_grant(app, monkeypatch):
    A, _ = app
    effects = []
    monkeypatch.setattr(A, 'compose', lambda *a, **kw: effects.append(a) or (0, ''))
    status, headers, _ = request(A, 'OPTIONS', '/api/start', headers={
        'Host': f'127.0.0.1:{A.APP.port}', 'Origin': 'https://attacker.invalid',
        'Access-Control-Request-Method': 'POST',
        'Access-Control-Request-Headers': A.SESSION_HEADER + ', Content-Type',
    })
    assert status >= 400
    assert 'access-control-allow-origin' not in {name.lower() for name in headers}
    assert effects == []


def handler_routes(A):
    """Read route comparisons and report path conditions that need an explicit review."""
    routes, other_forms = set(), set()
    parsed_path = ast.dump(ast.parse('urllib.parse.urlsplit(self.path).path', mode='eval').body)

    def is_path(node):
        return (isinstance(node, ast.Name) and node.id == 'path') or ast.dump(node) == parsed_path

    for method in ('GET', 'POST'):
        lines, first_line = inspect.getsourcelines(getattr(A.Handler, 'do_' + method))
        tree = ast.parse(textwrap.dedent(''.join(lines)))
        conditions = []
        for node in ast.walk(tree):
            if isinstance(node, (ast.If, ast.While, ast.IfExp, ast.Assert)):
                conditions.append(node.test)
            elif isinstance(node, ast.comprehension):
                conditions.extend(node.ifs)
            elif isinstance(node, ast.match_case) and node.guard is not None:
                conditions.append(node.guard)
            elif isinstance(node, ast.Match):
                conditions.append(node.subject)
        for condition in conditions:
            uses = {id(node) for node in ast.walk(condition) if is_path(node)}
            if not uses:
                continue
            covered = set()
            for node in ast.walk(condition):
                if not isinstance(node, ast.Compare):
                    continue
                operands = [node.left, *node.comparators]
                direct = {id(value) for value in operands if is_path(value)}
                if not direct:
                    continue
                found = set()
                for value in operands:
                    if is_path(value):
                        continue
                    if isinstance(value, ast.Name):
                        paths = getattr(A, value.id, ())
                    else:
                        try:
                            paths = ast.literal_eval(value)
                        except (ValueError, TypeError):
                            continue
                    if isinstance(paths, str):
                        paths = (paths,)
                    if isinstance(paths, (tuple, list, set, dict)):
                        found.update((method, path) for path in paths
                                     if isinstance(path, str) and path.startswith('/'))
                if found:
                    routes.update(found)
                    covered.update(direct)
            if uses - covered:
                other_forms.add((method, first_line + condition.lineno - 1, ast.unparse(condition)))
    return routes, other_forms


def test_both_credentials_are_required_on_every_protected_route(app, monkeypatch):
    A, _ = app
    routes, other_forms = handler_routes(A)
    print(f'Routes found in the shipped handler: {len(routes)}; other path conditions: {len(other_forms)}')
    for method, line, expression in sorted(other_forms):
        print(f'Handler.do_{method}, line {line}: {expression}')
    # An exception must name one method, line and expression, with its reason; stale entries fail too.
    explained = {}
    assert all(isinstance(reason, str) and reason.strip() for reason in explained.values())
    assert set(explained) <= other_forms, 'Remove stale path-condition exceptions'
    assert not other_forms - set(explained), 'Unreviewed path conditions are listed above'
    assert routes
    public = {
        ('GET', '/'): 'the public static interface contains no session credentials',
        ('GET', '/index.html'): 'the same public static interface',
        ('POST', '/handoff'): 'a separate one-time launch token gates session enrollment',
        ('POST', '/handoff/proof'): 'proves the one-time launch token without granting a session',
    }
    assert set(public) <= routes
    protected = routes - set(public)
    assert protected
    effects, lines = [], []

    def sentinel(name, result):
        def record(*a, **kw):
            effects.append(name)
            return result
        return record

    monkeypatch.setattr(A.subprocess, 'run', sentinel('subprocess.run',
                        SimpleNamespace(returncode=1, stdout='', stderr='blocked')))
    monkeypatch.setattr(A.subprocess, 'Popen', sentinel('subprocess.Popen', None))
    monkeypatch.setattr(A, 'run_child', sentinel('run_child', (1, '', '', 'failed')))
    for name in ('compose', 'miner_exec', 'run_judge_sh'):
        monkeypatch.setattr(A, name, sentinel(name, (1, 'blocked')))
    monkeypatch.setattr(A, 'settings', sentinel('settings', {}))
    monkeypatch.setattr(A, 'save_settings', sentinel('save_settings', None))
    monkeypatch.setattr(A, 'write_private_json', sentinel('write_private_json', None))
    monkeypatch.setattr(A, '_fetch', sentinel('_fetch', (503, {})))
    monkeypatch.setattr(A, '_get_json', sentinel('_get_json', {}))
    monkeypatch.setattr(A.APP, 'issue_code', sentinel('issue_code', None))
    A.APP.code_sinks = [lines.append]
    host = f'127.0.0.1:{A.APP.port}'
    headers = {'Host': host, 'Origin': 'http://' + host, 'Sec-Fetch-Site': 'same-origin',
               'Content-Type': 'application/json'}
    body = json.dumps({'slot': 0, 'for': 'recovery', 'address': 'dendra1' + 'q' * 38,
                       'on': True, 'enabled': True})
    for method, path in sorted(protected):
        status, _, _ = request(A, method, path, body=body if method == 'POST' else None, headers=headers)
        assert status == 401, (method, path, status)
        assert effects == [], (method, path, effects)
        assert lines == [] and A.APP.codes == {}, (method, path)

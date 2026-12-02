"""A journal failure stops deposits in the shipped miner loop."""
import pytest

from test_miner_loop import World, crypto, md


@pytest.fixture
def world(tmp_path, monkeypatch):
    generate = crypto.gen_keypair

    def pair():
        # Keep this journal test independent of the existing Windows binary-file defect.
        while True:
            sk, pk = generate()
            if b'\n' not in crypto.sk_to_bytes(sk):
                return sk, pk

    monkeypatch.setattr(crypto, 'gen_keypair', pair)
    return World(tmp_path, monkeypatch, reqs=['job-journal'])


def test_corrupt_journal_stops_every_service_pass(world):
    path = world.keydir / md._JOURNAL
    path.write_text('{bad', encoding='utf8')
    world.go(passes=2)
    assert world.generations == world.deposits == world.commit_calls == []
    assert world.hb()['journal_error']['kind'] == 'read'
    assert path.read_text(encoding='utf8') == '{bad'


def test_unsynced_journal_never_deposits_or_anchors(world, monkeypatch):
    monkeypatch.setattr(md.os, 'fsync', lambda fd: (_ for _ in ()).throw(OSError('sync failed')))
    world.go(passes=2)
    assert len(world.generations) == 2
    assert world.deposits == world.commit_calls == []
    assert world.hb()['journal_error']['kind'] == 'write'


def test_service_recovers_only_after_journal_sync_succeeds(world, monkeypatch):
    failed = True
    sync = md.os.fsync

    def fsync(fd):
        if failed:
            raise OSError('sync failed')
        sync(fd)

    def recovered(passes):
        nonlocal failed
        if passes == 1:
            assert world.deposits == world.commit_calls == []
        failed = False

    monkeypatch.setattr(md.os, 'fsync', fsync)
    world.on_sleep = recovered
    world.go(passes=2)
    assert len(world.generations) == 2
    assert len(world.deposits) == len(world.commit_calls) == 1
    assert world.hb().get('journal_error') is None

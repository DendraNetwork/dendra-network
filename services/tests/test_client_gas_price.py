"""Bench of the fee options `client.tx_from` puts on a signed transaction.

The mainnet's nodes set a non-zero node.minimum_gas_prices, so an `open-job` sent without a fee is refused at
CheckTx. The client follows the rule of chain/cmd/dendra-gateway/gas.go::gasPrice:
  * DENDRA_MIN_GAS_PRICES, a plain decimal of at most 18 digits after the point, then `udndr`;
  * dendra-testnet with no price (or a zero one): no fee option, the argv as it always was;
  * any other chain with no price, a zero price or a malformed one: refused before any call to dendrad;
  * a good price: `--gas auto --gas-adjustment 1.6 --gas-prices <price>`, before the `--` terminator.
The cases run the real `tx_from`; only the subprocess runner and the chain id lookup are replaced.
"""
import os
import sys

import pytest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import client as dc  # noqa: E402

PRICE = "0.0025udndr"
MAINNET = "dendra-mainnet-1"


def _run(monkeypatch, chain, price, sub="open-job", positionals=("job1", "500")):
    """Calls the real `tx_from` on `chain` with the price variable set to `price` (None = unset).
    Returns the list of commands the runner was handed."""
    seen = []
    monkeypatch.setattr(dc, "_node", lambda: [])
    monkeypatch.setattr(dc, "_keys", lambda: [])
    monkeypatch.setattr(dc._cid, "chain_id", lambda *a: chain)
    monkeypatch.setattr(dc, "run", lambda cmd, t=120: seen.append(list(cmd)) or '{"code":0}')
    if price is None:
        monkeypatch.delenv("DENDRA_MIN_GAS_PRICES", raising=False)
    else:
        monkeypatch.setenv("DENDRA_MIN_GAS_PRICES", price)
    dc.tx_from("gen", sub, *positionals)
    return seen


@pytest.mark.parametrize("sub,positionals", [("open-job", ("job1", "500")),
                                              ("settle-semantic", ("job1", "7", "5000"))])
def test_mainnet_with_a_price_carries_the_three_gas_options(monkeypatch, sub, positionals):
    seen = _run(monkeypatch, MAINNET, PRICE, sub, positionals)
    assert len(seen) == 1
    cmd = seen[0]
    assert "--gas" in cmd and cmd[cmd.index("--gas") + 1] == "auto"
    assert "--gas-adjustment" in cmd and cmd[cmd.index("--gas-adjustment") + 1] == "1.6"
    assert "--gas-prices" in cmd and cmd[cmd.index("--gas-prices") + 1] == PRICE
    term = cmd.index("--")
    assert all(cmd.index(f) < term for f in ("--gas", "--gas-adjustment", "--gas-prices"))
    assert cmd[term + 1:] == list(positionals)


def test_a_price_with_eighteen_decimals_is_accepted(monkeypatch):
    price = "0." + "0" * 17 + "1udndr"
    cmd = _run(monkeypatch, MAINNET, price)[0]
    assert cmd[cmd.index("--gas-prices") + 1] == price


@pytest.mark.parametrize("price", [
    None,                                  # absent
    "",                                    # empty
    "0udndr", "0.0udndr", "000.000udndr",  # zero
    "0.0025", "udndr", "-1udndr", "1e-3udndr", " 0.0025udndr", "0.0025udndr ", "0.0025 udndr", "0.0025UDNDR",
    "0,0025udndr", "1.udndr", ".5udndr", "0.0025udndr\n",   # malformed
    "0." + "0" * 18 + "1udndr",           # 19 decimals
])
def test_mainnet_without_a_usable_price_is_refused_before_dendrad(monkeypatch, price):
    seen = []
    with pytest.raises(dc.GasPriceError) as refused:
        seen = _run(monkeypatch, MAINNET, price)
    assert seen == []
    assert isinstance(refused.value, dc.BeforeEscrowError)   # the free tier hands its quota back on this type
    assert "DENDRA_MIN_GAS_PRICES" in str(refused.value)


def test_no_call_reaches_the_runner_when_the_price_is_refused(monkeypatch):
    calls = []
    monkeypatch.setattr(dc, "_node", lambda: [])
    monkeypatch.setattr(dc, "_keys", lambda: [])
    monkeypatch.setattr(dc._cid, "chain_id", lambda *a: MAINNET)
    monkeypatch.setattr(dc, "run", lambda cmd, t=120: calls.append(cmd) or "")
    monkeypatch.delenv("DENDRA_MIN_GAS_PRICES", raising=False)
    with pytest.raises(dc.GasPriceError):
        dc.tx_from("gen", "settle-semantic", "job1", "7", "5000")
    assert calls == []


@pytest.mark.parametrize("price", [None, "", "0udndr", "0.000udndr"])
def test_testnet_without_a_price_keeps_the_argv_unchanged(monkeypatch, price):
    cmd = _run(monkeypatch, "dendra-testnet", price)[0]
    assert cmd == ["dendrad", "tx", "jobs", "open-job", "--from", "gen", "--keyring-backend", "test",
                   "--chain-id", "dendra-testnet", "--yes", "--output", "json", "--", "job1", "500"]


def test_testnet_with_a_price_pays_it(monkeypatch):
    cmd = _run(monkeypatch, "dendra-testnet", PRICE)[0]
    assert cmd[cmd.index("--gas-prices") + 1] == PRICE


def test_testnet_with_a_malformed_price_is_still_refused(monkeypatch):
    with pytest.raises(dc.GasPriceError):
        _run(monkeypatch, "dendra-testnet", "free")

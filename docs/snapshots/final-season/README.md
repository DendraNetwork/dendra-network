# Final Testnet Season: the payout list

This directory seals what the Final Testnet Season paid, address by address. It is written once, after
the season's last day was ranked and every amendment was sent, and it is never edited afterwards: the
digests below would stop matching.

## Files

- `season-list.json`: every address the payout account paid for the season and its total in udndr
  (`paid_udndr`), the payout transactions of each week (`payments`), the four amendments with their
  transactions (`amendments`), the SHA-256 of each daily ranking it was computed from (`rankings_sha256`),
  and the last height of the season (`season_end_height`). Keys are sorted and the file carries no date, so
  computing it again gives the same bytes.
- `season-list.json.sha256`: the SHA-256 of that file.
- `rankings.SHA256SUMS`: the SHA-256 of the 31 daily rankings (days 0 to 30), in the format `sha256sum -c`
  reads. They are the files served under `/final-season/v1/ranking/` of the testnet API.
- `concentration.json`: how the paid total is spread over the addresses, computed from `season-list.json`
  alone: the share of the first 1, 10 and 100 addresses in basis points, and the Nakamoto coefficient
  (the fewest addresses that together hold more than half). An address is not a person: one party can hold
  several, so the coefficient is an upper bound on how many parties it takes.

## What the list states, and how to check it

`total_paid_udndr` is what the payout account sent with a season memo, read from the chain, and the list
is refused when it differs from what the rankings and the amendments add up to. To compute it again from
the public rankings and a testnet node that serves the whole history (the payer is the `season-payer`
account of `chain/project-accounts.json`):

```
cd prototype/mode-a
python3 final_season_payout.py --season-list season-list.json --payer dendra1dwz6zavyfl87wn724sgy3m8c3jhej3dsztu4al \
  --doubled-from-day 4 --rankings https://testnet-api.dendranetwork.com/final-season/v1/ranking \
  --node <the RPC address of that node>
sha256sum season-list.json
```

The checks it runs are in `final_season_payout.py` (`--season-list`). The concentration is computed by
`the_proof.py::nakamoto` on `paid_udndr`.

## What was not paid

Amendment 4 (`prototype/mode-a/final_season_amendments/amendment-004.json`) lists, under `set_apart`, three
rows of days 22 and 23 that were not paid: for those days no relay deposit of the identity proves a kit
recent enough, and a row is paid only on that proof. No new mechanism was added for them. `set_aside_udndr`
in the list counts something else: amounts ranked to an address that could not be paid.

## Reporting an error

Each address in the list is credited in the mainnet genesis, and the genesis does not wait for a review
period. If your line looks wrong, report it on the project's Discord server with the evidence: the day and
the row of a published ranking that gives your address an amount the list does not carry, or a payout
transaction from the payer above that the list misses. Each report is checked against the published
rankings and the chain. When the evidence holds, the difference is sent to your address from a project
account, before or after genesis. Nothing changes without that evidence.

# Schemas of the public Cosmos chain registry

Two files of [cosmos/chain-registry](https://github.com/cosmos/chain-registry), copied without a change from commit
`d0bc32327f5c0102bd258ba9cb145f06b52fd021`, under that repository's licence (Creative Commons Attribution 4.0).

| File | SHA-256 |
|---|---|
| `chain.schema.json` | `29179f065458081d153031dbd1f07e53fa446e1c28c298f0d2cecc6a8b580edb` |
| `assetlist.schema.json` | `233d6ea8600d51001e3c8c669bd9261547cdfebb2ab9ba43163154fdd9c4706f` |

`deploy/networks/chain_registry.py --submission` checks its files against them. The public registry may have changed its
schemas since: compare them before you send a request.

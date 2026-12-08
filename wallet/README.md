# Dendra Wallet

A lightweight wallet for Dendra's mainnet.

## Web wallet (Windows, Linux, macOS: any browser)

`wallet/web/` holds the whole wallet: `index.html` plus the `vendor/` bundle it loads. There is nothing to
install, but the page must be **served over HTTP** rather than opened as a `file://`, because a browser
refuses the module import otherwise. The site publishes it at `https://app.dendranetwork.com/wallet/`, and the page takes its stylesheet
and fonts from the site (`../assets/dendra.css`, `../fonts/`). Served from `wallet/web/` alone, the wallet
works the same, without its styles. It signs and broadcasts locally: **your keys never leave the browser tab**, and
the page makes no third-party request at all.

Features:
- Create a new wallet (24-word mnemonic) or import an existing one.
- Show your `dendra1…` address and DNDR balance.
- Send DNDR (MsgSend, signed client-side, broadcast to the public RPC).
- Open the account of a new address.
- Read-only network view: total supply, registered miners, verification mode.

Configuration (under *Advanced*): the **RPC** and **REST** endpoints. The mainnet defaults point at the
project's gateway (`https://api.dendranetwork.com/rpc` and `/rest`). The chain-id is read from the chain
endpoint before signing.

## Use another wallet

The wallet page can ask a compatible browser wallet to add Dendra. For manual setup or an explorer,
use [chain.json](web/chain-registry/chain.json) and [assetlist.json](web/chain-registry/assetlist.json).
Run `python3 deploy/networks/chain_registry.py --check` from the repository root to verify the files
against the source. Run the same command without `--check` to regenerate them.

[CosmJS](https://github.com/cosmos/cosmjs) is **served from this repository**, not from a CDN:
`wallet/web/vendor/cosmjs-0.39.0.js`. This is deliberate: a recovery phrase is typed on this page, and a
dynamic `import()` accepts no `integrity` attribute, so a CDN could run different bytes next to the seed
with nothing to check them against. The bundle is rebuilt by `bash wallet/build-vendor.sh` from a
committed lockfile, so a third party can reproduce its SHA-256.

The recorded SHA-256 is
`36cd4a3831158fce8730079052e546a3dbd5211308cde939ccbf4b540c06bea4`.
The machine-readable record is `wallet/vendor-build/cosmjs-0.39.0.js.sha256`.
From the repository root on Linux (or WSL), with Node `20.20.2`, npm `10.8.2` and the
committed lockfile (esbuild `0.28.1`), choose the check for your checkout:

```bash
bash wallet/build-vendor.sh --check
# Public clone without sites/: rebuild and check the source copy only.
bash wallet/build-vendor.sh --check-source
```

Both commands install the locked dependencies and rebuild in a temporary directory, without
changing repository files. `--check` compares the recorded digest with the rebuild and both
`wallet/web/vendor/cosmjs-0.39.0.js` and `sites/app/wallet/vendor/cosmjs-0.39.0.js`.
`--check-source` compares the record with the rebuild and `wallet/web/vendor/cosmjs-0.39.0.js`;
its output states that the served copy is excluded. The repository's served-wallet guard also
hashes both local copies against the record, without npm or network.

Check the bytes users receive from a server, without npm or a build, with:

```bash
bash wallet/build-vendor.sh --check-served \
  https://app.dendranetwork.com/wallet/vendor/cosmjs-0.39.0.js
```

`--check-served` accepts one or more URLs. It requires HTTP 200 and hashes each response body
without decompression or line-ending conversion. It prints the URL, HTTP status and received
digest, so even a change from LF to CRLF fails the check. It does not follow redirects.
All check modes remove temporary files. Exit 0 means every checked digest matches; 1 means a
difference, a missing or malformed digest, or a non-200 response; 2 means a check could not be
measured, such as a failed install, a missing tool, a connection failure or a timeout. When
checking multiple URLs, an unreadable response makes the result 2 even if another mismatches.

On pushes and pull requests, the source CI runs `--check` and the public mirror CI runs
`--check-source`. Both then run `--check-served` against the published bundle. Checkout rules
keep the committed bundle bytes unchanged across line-ending settings. These checks detect
changed checkout or served bytes; they do not pin the bundle inside a user's browser.

In normal build mode, two checks cover the page itself, and their reach is limited: the script
refuses to finish unless `wallet/web/index.html` loads that bundle, and it refuses the CDN it replaces,
`cdn.jsdelivr.net`, **by name**. It does not list other hosts, so a second import added from elsewhere
would pass both checks; only review catches that.

## Running your own node

> **Node operators:** browser wallets require **CORS** on the node. The launch kit enables it automatically
> (`cors_allowed_origins = ["*"]` on the RPC + `--api.enabled-unsafe-cors` on the REST). If you run a custom
> node, enable both or the wallet's requests will be blocked by the browser.

## Security notes

- Keys are held **in memory in the browser tab**; closing the tab forgets them (import your
  mnemonic to restore).
- The recovery phrase is the wallet: whoever holds it controls its funds, and nobody can recover it for you.
- Always verify the recipient address and the amount before sending.

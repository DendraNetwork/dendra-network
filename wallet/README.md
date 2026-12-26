# Dendra Wallet

A lightweight wallet for Dendra's mainnet.

## Web wallet (Windows, Linux, macOS: any browser)

`wallet/web/` holds the whole wallet: `index.html` plus the `vendor/` bundle it loads. There is nothing to
install, but the page must be **served over HTTP** rather than opened as a `file://`, because a browser
refuses the module import otherwise. The site publishes it at `https://wallet.dendranetwork.com/`,
an address that holds nothing else, and still at `https://app.dendranetwork.com/wallet/`, its first address. What you
save in a browser (names, contacts) stays at the address where you saved it. The page takes its stylesheet
and fonts from the site (`/assets/dendra.css`, `/fonts/`). Served from `wallet/web/` alone, the wallet
works without the shared styles. Use HTTPS in production. The local wallet signs in the tab.
The first address no longer asks for recovery words: Import there points to the wallet's own address.
The extension wallet holds its own keys and prompts for each signature. When it says that the key of an account cannot sign directly, the
page asks it for the amino form instead, and compares every field of what comes back with what it asked. Viewing a public address requires no signer.

## Wallet V1

### Accounts

Choose Create, the browser extension option, Import or Watch. To add another account, choose Switch wallet and
Add a wallet. A switch clears the draft, approval, QR and history. Unlocked local accounts stay in memory
until Lock all, page exit or reload. Lock all drops all local signers, the connection and everything typed, in this tab and
in every other tab of the wallet.
Manage extension permissions separately in the extension. An extension account change requires a fresh connection.
A watch view cannot send or open an account. Always check the full address and access mode.

### A wallet kept on this device

A local wallet is open in its tab only, unless you choose Keep this wallet on this device. The page then asks for
three of the recovery words and for a password of at least 12 characters, and keeps one wallet in this browser.

- What is kept: the recovery words, encrypted with the password (PBKDF2-SHA-256, 2,000,000 rounds, then
  AES-256-GCM), under `dendra.wallet.vault.v1`. The address can be read without the password. The page sends neither the words
  nor the password.
- Where: at `https://wallet.dendranetwork.com` or a loopback address only. No other address offers it.
- The recovery words on paper stay the only recovery. A browser may erase what it stores. Nobody can reset the password.
- Someone who copies the browser's data can try passwords for as long as they like. Do not reuse this password,
  and do not keep a wallet on a shared device.
- If the browser offers to store this password, refuse. Anyone at that computer could then open the wallet.
  Do not use the address or the recovery words as the password: the page refuses them.
- It locks after 5 minutes without use (1, 5 or 15), when the clock of the device is set back, and when you leave the page.
  Each tab has its own clock, which locks the kept wallet in that tab only: another wallet open there, or a new phrase being
  written down, stays. An unlock stays in its tab too. Lock all, and a change or a removal of the kept wallet, reach every tab.
- A wallet that is not kept shows its words with the same button, Show my 24 words, and without a password.
- The password is asked again to show the words of a kept wallet and to remove it. Without the password, removal asks for the
  last six characters of the address and a tick on "I have my 24 words".
- To change the password, open the wallet with its words and keep it again.
- After a removal or a new password, the browser can leave the old copy on its disk for some time. If someone knows the old
  password, move your DNDR to a new wallet.
- A saved wallet that this version cannot read is left as it is, until you remove it. The page removes it on the tick alone,
  and on the end of the address when one is written in it.
- A private window erases the kept wallet when it closes. The page says so when the browser does not promise to keep it.

Rename changes the label in this tab. The optional checkbox saves only a nickname and a public address in
browser storage under dendra.wallet.bookmarks.v1. Anyone using that browser profile or scripts on the same origin
can see those bookmarks. Avoid personal information in labels. Uncheck and save to remove a bookmark.
After reload, choose Switch wallet to view a saved address. Connect the extension or restore a local wallet to sign.
Saved names do not identify a signer. Only use recovery words dedicated to this Dendra wallet.
Concurrent edits in different tabs may replace each other. Use one tab when editing bookmarks.

### Payments and history

- Create or restore a local wallet, connect a desktop extension wallet account, or view a public address.
- Compare the full address before sharing it. The QR encodes the plain Bech32 address and is drawn locally.
- Show or mask the DNDR balance. Only signing accounts can request the opening credit.
- Review the amount, public memo, fee and remaining balance before confirming. Max simulates the transfer
  with a fee reserve. A changed fee, amount, balance or recipient requires another review.
- Keep the transaction ID. If the result is unknown, check inclusion before trying again. The page blocks
  repeats for the same address while the outcome is unresolved. The tab keeps that public ID through a reload. For
  the wallet kept on this device it is stored beside it (`dendra.wallet.inclusion.v2`), so every tab shows it after the unlock.
  For another wallet, closing the tab clears it: check the original ID independently before you pay again.
- When the chain answers that it does not know the payment, the page offers to forget it. Compare the balance first.
- A lock during a payment says whether the payment had left. Its result is shown when the account is open again.
- Browse confirmed transfers in groups of 20. Both RPC and REST nodes receive the public address.
  Activity needs the REST node info route and indexed transaction searches for transfer.sender and
  transfer.recipient. Bank events can include network fees. History is neither a payout report nor
  a complete ledger on a pruned node.
- Use Network settings to view the chain ID and change nodes. A custom node receives your queries. Check its
  operator before use. Signing requires the mainnet chain ID shown by the page and verified again by RPC.

### My miners

The card reads every miner of the chain, page by page, and shows those that the open account created: their state, their stake,
what the chain asks for today, what is missing, and the withdrawals under way. A read that fails is reported as a failed read,
never as zero or as an empty list. The withdrawals come from the transactions of the account, so a node that dropped its old
transactions can leave some out. Each stays in the list for a week after its date, because the chain can hold it while a job is
open and writes its return in no transaction. When a miner has left the chain, the withdrawals asked for before stay listed under
its ID; the rest of its stake comes back after the same wait, and the card says that it cannot list that part.

- **Add stake** moves an amount from the balance to the stake of the miner. **Withdraw stake** asks for an amount back: it returns to
  the balance after the wait set by the chain, and a penalty can still reduce it until then.
- Both use the same review, fee and confirmation as a payment, and one transaction at a time. The review is asked for again when the
  stake, or what the chain asks for, changed in the meantime.
- A miner that only pays this account is listed without a button: its stake belongs to the account that created it, which the card
  names. When that is the key of the machine, the stake moves with `dendra-miner stake add` and `dendra-miner stake withdraw`.
- An extension that can sign only in amino is accepted for payments and stake. The page compares the document that comes back with the
  one it asked for, and sends its own copy. It does the same with a document signed directly.
- A transaction that was forgotten, or that a node refused, leaves its sequence number behind. The page signs nothing with another
  number for that account until the chain has shown one that used it: a node that hides a transaction cannot have it paid twice.
  When the node gives a higher number, the page asks whether another device sent something before it goes on.

The project plays the card in a real browser, then on broken copies of the page, and moves a stake on a disposable chain.

## Let someone manage your stake

An account that created a miner can let another account move its stake until a day it chooses, 7, 30 or 90 days after the last
block. The page gives two authorizations and no other, each with its own box: withdraw from the stake, and add to it from the
balance. The chain sets no limit of amount for either one. The account that is named, or any other that it lets act for it, can take
the whole stake out of work, or lock the whole balance in it. With both, it can lock the coins again each time they come back. These
two authorizations do not let it send coins, change who is paid, or change the key of the miner. An authorization with no end, or for
another message, is never signed here.

- The review names what the same account can already do with authorizations given before, here or with another tool. They stay.
- An authorization for `MsgExec`, which only another tool gives, lets its holder do anything in your name: an account needs no
  authorization from itself, so what it wraps in your name is accepted. The page says so, and takes it back before the others.
- Coins that are withdrawn go back to the balance, not to the stake. When the chain asks for a stake, the miner gets no jobs until its
  owner adds it again.
- An account that may withdraw can also use up the withdrawals that a miner can have at once (`stake.max_unbonding_entries`) with very
  small amounts. The owner then waits until one of them comes back before it can ask for its own.
- The password of a kept wallet is asked for each authorization, even when the wallet is open, and when its 24 words opened it.
- The key of a machine that runs one of your miners is refused: it is meant to hold about nothing.
- The card lists every authorization the account has given, wherever it was made. Those that this page did not make come first. A
  list that could not be read, or not to its end, is never shown as empty.
- **Take back all authorizations** reads the list again and takes back 50 at most in one transaction, those that can lock or move coins
  first, then goes on with the rest. An authorization stops once that transaction is in a block. What was already done stays done:
  coins added to the stake stay in it, and a withdrawal goes on.
- When another account has locked the whole balance, nothing is left for the network fee. Send a small amount to your own address, then
  take the authorizations back. The account you named can lock that amount too, if it is quick. Another account can then pay the fee
  (below).
- Taking an authorization back does not change the key of the machine.

**Stakes you manage for others** shows the miners of the accounts that authorized this one, 50 accounts at most, those with the
largest stakes first. A deposit comes from the balance of the owner and a withdrawal goes back to it. This account pays the network
fee. The withdrawal is then in no list of the owner's page, which says so: only its lower stake shows it. The page of the account that
asked for it does not count it among its own withdrawals.

The project plays both cards in a real browser, then on broken copies of the page. On a disposable chain it gives, uses and takes back
authorizations, and tries what an authorization must not allow.

### When nothing is left to pay the fee

A transaction can name another account as the one that pays its fee. No coin goes through your balance, so nothing can be locked on the
way. The page does not do this, and the program of the chain, `dendrad`, does. Below, `owner` is the name of your key in it, and `payer`
the name of the key that pays. Set the four values first, then run the commands in this order:

```bash
OWNER=dendra1...    # your address
PAYER=dendra1...    # the address that pays the fee
NAMED=dendra1...    # the account that you authorized
NODE=tcp://...      # the RPC address of a node

dendrad tx authz revoke "$NAMED" /dendra.jobs.v1.MsgAddStake --from "$OWNER" --fee-payer "$PAYER" \
  --fees 1000udndr --gas 200000 --chain-id dendra --node "$NODE" --generate-only -o json > unsigned.json
dendrad tx sign unsigned.json --from owner --sign-mode amino-json --chain-id dendra --node "$NODE" -o json > once.json
dendrad tx sign once.json --from payer --sign-mode amino-json --chain-id dendra --node "$NODE" -o json > twice.json
dendrad tx broadcast twice.json --node "$NODE"
```

Take back `/dendra.jobs.v1.MsgAddStake` first: it is the one that locks coins. The same commands take back
`/dendra.jobs.v1.MsgUnbondStake`. When the two keys are on two computers, carry `once.json` from the first to the second.

## Install it, and stay current

At its own address the wallet can be installed on a phone or a computer. On Android, open the menu of Chrome, then Add to
Home screen or Install app. On iPhone, in Safari, Share, then Add to Home Screen. The installed page may not see a wallet
saved in Safari: open it, then save the wallet again there with your 24 words.

An installed page can stay open for weeks, so the page checks that it is the current one. `version.json`, served beside it, holds
the SHA-256 of its script, and the script holds the SHA-256 of the page around it: a change of a text or of the default node is
another version too. The shared header and footer, added when the sites are assembled, and the files loaded by address are not part
of it. The page compares `version.json` with its own script when it comes back on screen, before it opens a wallet, before each
signature, and again after the approval in the extension, whose prompt can stay open for hours:

- the same: it goes on;
- another one: it locks and reloads, once for each version. When words or a payment exist only on the page, it does not reload by
  itself: it signs nothing, says so, and leaves you the button. The note also shows the 24 words of a wallet that is not kept, and
  asks once more before a reload that would clear words. When the reload brings nothing new, close the page and open it again. If
  you use your own node, type it again after a reload;
- no answer within 5 seconds, or not the expected answer: it signs nothing, says why and what to do. A kept wallet still opens, so
  that its 24 words can be shown.

To run the page yourself, serve `wallet/web/` on your own machine and open `http://localhost:8000/`:

```bash
python3 -m http.server --bind 127.0.0.1 8000 --directory wallet/web
```

It then needs your own node too: the public address of the chain answers 403 to a page served from another address than those of
the project. Give its RPC and its REST address in Network settings. Both must allow the origin `http://localhost:8000` (CORS).
Opened as a file, the page cannot read `version.json` and signs nothing. After a change of the page, `bash wallet/build-vendor.sh` writes
`version.json` again.

The project plays the page in a real browser before each release: a kept wallet, an old page that signs nothing, the
installation, and the password rules that the wallet shares with the chat page.
From the repository root, run `node wallet/tests/wallet.test.mjs` with Node 22 or later. These offline tests
use synthetic responses and a stub signer. They also exercise the bundled fee calculator and transaction
encoder. Before release, check direct signing, amino signing and rejection in the desktop extension wallet with a disposable account.
Switch accounts during approval. Rehearse a confirmed transfer, a refused transfer and recovery after a
lost response on an isolated network. Verify the balance, node identity, both transaction indexes, fee
calculation and receipt lookup on the intended gateway. Scan the address QR with an independent wallet.
Verify the deployed script policy for both wallet addresses, on a preview address of the app before the release and on the two
real ones after it, and compare the page and its library with the sources. The front of the public host must accept the new
address before the wallet site goes out, and the wallet site before the app. No trading or mining dashboard is included.

## Use another wallet

The wallet page can ask a compatible browser wallet to add Dendra. For manual setup or an explorer,
use [chain.json](web/chain-registry/chain.json) and [assetlist.json](web/chain-registry/assetlist.json).
Run `python3 deploy/networks/chain_registry.py --check` from the repository root to verify the files
against the source. Run the same command without `--check` to regenerate them.

[CosmJS](https://github.com/cosmos/cosmjs) is **served from this repository**, not from a CDN:
`wallet/web/vendor/cosmjs-0.39.0-b4d0b4fc5de9.js`. The name ends with the first 12 characters of the file's SHA-256.
This is deliberate: a recovery phrase is typed on this page, and a
dynamic `import()` accepts no `integrity` attribute, so a CDN could run different bytes next to the seed
with nothing to check them against. The bundle is rebuilt by `bash wallet/build-vendor.sh` from a
committed lockfile and [dendra-messages.js](vendor-build/dendra-messages.js), so a third party can reproduce its SHA-256.
That file lists the messages the page can sign: a payment, stake added to a miner, and stake asked back. Their bytes are in
[signing-vectors.json](tests/signing-vectors.json), which the chain's tests and the page's tests both recompute.

The recorded SHA-256 is
`b4d0b4fc5de953e3975f100f14b61268d79f931b6da546610db30fe5bcc4fab8`.
The machine-readable record is `wallet/vendor-build/cosmjs-0.39.0.js.sha256`.
From the repository root on Linux (or WSL), with Node `20.20.2`, npm `10.8.2` and the
committed lockfile (esbuild `0.28.1`), choose the check for your checkout:

```bash
bash wallet/build-vendor.sh --check
# Public clone without sites/: rebuild and check the source copy only.
bash wallet/build-vendor.sh --check-source
```

Both commands first compare `version.json` with the script of the page beside it, then install the locked dependencies and rebuild in a temporary directory, without
changing repository files. `--check` compares the recorded digest with the rebuild, the source copy in `wallet/web/vendor/` and every
copy the sites serve (`sites/wallet/vendor/`, `sites/app/wallet/vendor/`).
`--check-source` compares the record with the rebuild and the source copy only;
its output states that the served copies are excluded. The repository's served-wallet guard also
hashes the local copies against the record, without npm or network.

Check the bytes users receive from a server, without npm or a build, with:

```bash
bash wallet/build-vendor.sh --check-served \
  https://wallet.dendranetwork.com/vendor/cosmjs-0.39.0-b4d0b4fc5de9.js \
  https://app.dendranetwork.com/wallet/vendor/cosmjs-0.39.0-b4d0b4fc5de9.js \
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

- Keys are held **in the browser tab** while a wallet is open. A wallet that was not kept on the device needs its
  recovery words again after the tab is closed; a kept one needs its password.
- The recovery phrase is the wallet: whoever holds it controls its funds, and nobody can recover it for you.
- Always verify the recipient address and the amount before sending.

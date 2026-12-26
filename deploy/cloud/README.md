# Mine on a rented GPU pod

Use the mainnet cloud image on a RunPod, Vast or octa.space rental that supports a custom Linux/amd64 image, an NVIDIA GPU and a detachable persistent volume. Ollama and the Go miner run in the same container. The miner uses the signed mainnet declaration in the image and makes outbound connections. Leave inbound ports closed.

## Choose the image on your own computer

The cloud images of the earliest releases were built for the retired testnet, and the verifier below refuses them. Choose a mainnet pod release that has passed the pod rehearsal. Its release assets include `cloud-image.txt`, `SHA256SUMS` and `SHA256SUMS.sig`.

From a trusted Dendra checkout on your computer, use the kit's `dendra-updater` on your PATH. If needed, build the binary with the Go toolchain named in the checkout. The public checkout places the Go sources under `chain/`.

```bash
mkdir -p "$HOME/.local/bin"
export PATH="$HOME/.local/bin:$PATH"
(cd chain && go build -o "$HOME/.local/bin/dendra-updater" ./cmd/dendra-updater)
```

Set `TAG` to the release tag you selected. Refresh the signed revocations and read the consensus epoch from the signed network declaration's HTTPS service. Run these commands in Bash from the checkout root.

```bash
set -euo pipefail
git fetch --no-tags origin 'refs/tags/revoke-*:refs/tags/revoke-*'
dendra-updater network verify --kit "$PWD" deploy/networks/mainnet.conf
info=$(sed -n 's/^config_url=//p' deploy/networks/mainnet.conf)
epoch=$(curl -q --proto '=https' --proto-redir '=https' -fsSL --max-time 30 --max-filesize 65536 "$info" |
    tr -d '\r' | sed -n 's/^CONSENSUS_EPOCH=//p')
[[ $epoch =~ ^[1-9][0-9]*$ ]]
bash deploy/cloud/provider-update.sh verify "${TAG:?set the mainnet pod release tag}" "$epoch"
```

Copy the complete `ghcr.io/dendranetwork/dendra-miner-cloud@sha256:…` printed by the verifier into the provider's image field. The signed release checksum list authenticates the file containing that digest.

## Start the rental

1. Select one NVIDIA GPU. Attach a persistent local ext2/3/4, XFS or Btrfs volume that the provider can reattach to a replacement container. Choose single-host attachment. The entry point refuses network, FUSE, ephemeral and unrecognized filesystem types. A local filesystem on a block device reports the same type even if the provider can attach that device to multiple hosts. Record its volume ID. Mount it at `/workspace`, or set `DENDRA_WORKSPACE` to its absolute mount point.
2. Set **`DENDRA_PAYOUT_ADDRESS`** to the public `dendra1…` address of a wallet you control off the rental. Keep the wallet's recovery words on your own computer.
3. By default the miner sizes its model from the card and the mainnet registry. To select a model yourself, set `DENDRA_MODEL_ID` to a work model that fits, for example `text-8gb`. On a multi-GPU offer, expose one card or explicitly allow the other cards to sit idle with `DENDRA_ALLOW_IDLE_GPUS=1`.
4. Select the image's default entry point and user. Disable any SSH or notebook launch mode that replaces the entry point. The initial root process prepares the volume, then switches to UID 65532 before opening keys or starting Ollama. On a provider with an on-start command, use `exec /opt/dendra/docker/cloud-start.sh`. End the rental in the provider console when finished.
5. The first start downloads and verifies the mainnet model and embedder. Allow time and disk space for both. The Go miner checks that the work model is on the GPU. The pod creates its work key and waits for the owner to register it. The owner pays the registration stake and fee. The operator account also needs funds to exist on chain.

The pod can search the web for the questions of its jobs once the release allows its model. Leave `DENDRA_WEB_SEARCH` unset to keep it on, set it to `sources` for the open sources only, or to `off`. If several of your machines share one internet address, set `DENDRA_WEB_SEARCH_MACHINES` to their number. While the search runs, only root and the miner's user can write in `/tmp`.

The address in `DENDRA_PAYOUT_ADDRESS` is both the owner and the beneficiary. Only the owner can change the payout or withdraw the stake. The provider can read the pod's work key and its passphrase on the attached volume and can act as the miner. Keep the owner key on your own computer. Back up the entire `dendra-mainnet/` directory privately, including the keyring, passphrase, encryption and VRF keys, and state. A local file lock prevents a second concurrent start on the same host. Use one live pod per volume.

### Sign the registration on your own computer

1. Read the identity and operator address with `dendra-miner keys address /data/keys` as UID 65532. Download the unsigned `/data/keys/owner-create-miner.json` through the provider console. The miner log reports the stake and fee. Check both against the current chain terms on your trusted node. If the operator has no account, open it with a small transfer to the verified operator address.
2. On your computer, inspect the full transaction before signing. It must contain exactly one `MsgCreateMiner` for the expected identity, operator, encryption key and VRF key. Both `creator` and `payout_address` must equal your wallet address. Check the stake, fee, gas and transaction options. Use your own trusted node for the chain ID, owner account number and sequence. Sign with your local owner key using the release's `dendrad tx sign`, then broadcast the signed file through that node. Confirm inclusion with code zero.
3. A restart with the same volume resumes an existing owner registration. If it has expired, review and sign the new request. An active miner created by a previous wallet-mode image keeps its original on-chain creator. Moving it to owner mode requires the owner's new registration and a separate volume. Account for the old miner's stake and outstanding work before retiring it.

After reviewing the unsigned file, use your trusted checkout and local keyring for the following commands. Set `OWNER` to your public owner address. Read the owner's current account number and sequence from the query and set `ACCOUNT_NUMBER` and `SEQUENCE` accordingly.

```bash
RPC=$(sed -n 's/^node=//p' deploy/networks/mainnet.conf)
CHAIN_ID=$(sed -n 's/^chain_id=//p' deploy/networks/mainnet.conf)
dendrad query auth account "$OWNER" --node "$RPC" -o json
dendrad tx sign owner-create-miner.json --from "$OWNER" --chain-id "$CHAIN_ID" --offline \
  --account-number "${ACCOUNT_NUMBER:?}" --sequence "${SEQUENCE:?}" --output-document owner-signed.json
dendrad tx broadcast owner-signed.json --node "$RPC" -o json
```

## Check the registration and payment

In the provider’s root terminal, run the following after startup. Record the identity, operator address and chain transaction hash in your own log.

```bash
as_miner() { setpriv --reuid=65532 --regid=65532 --clear-groups "$@"; }
as_miner dendra-miner keys address /data/keys
as_miner dendra-miner reading registration
as_miner dendra-miner status --health
cat /data/keys/availability-last.json
```

From your own computer, set `MID`, `OPERATOR`, `WALLET` and `PROOF_TX` to those public values. Read independently through a trusted, synced mainnet node.

```bash
RPC=$(sed -n 's/^node=//p' deploy/networks/mainnet.conf)
q() { dendrad query "$@" --node "$RPC" -o json; }
q jobs get-miner "$MID" | jq '.miner | {miner_id,operator,creator,payout_address,enc_pubkey,vrf_pubkey,stake}'
q tx "$PROOF_TX" | jq '{height,code,messages:.tx.body.messages}'
q bank balances "$WALLET"
q bank balances "$OPERATOR"
```

Check that `operator` is the pod’s address and both `creator` and `payout_address` are your wallet address. A proven availability receipt must resolve to an included, successful `MsgProveAvailability` for that identity. For a paid job, record the assigned primary, commit and settlement. Once the chain releases the pay, compare the wallet and operator balances at the blocks on either side of the payout. Account for other activity and fees at those heights.

```bash
q jobs assigned-committee "$JOB"
q jobs get-commit "${JOB}__${MID}"
q jobs get-job "$JOB"
for addr in "$WALLET" "$OPERATOR"; do
    q bank balances "$addr" --height "$((PAY_HEIGHT - 1))"
    q bank balances "$addr" --height "$PAY_HEIGHT"
done
```

## Replace the image

Record the running release tag, digest, volume ID and miner identity. Verify the next release, stop the old container, and redeploy from its verified digest with the **same volume ID**, mount point and owner address. Check the running digest, a fresh heartbeat, and the on-chain creator, operator, payout, encryption key and VRF key. Before a manual rollback, refresh the signed revocations and epoch as above and run `verify` again for the previous tag. Redeploy only if its verified digest matches the saved digest, then repeat the health checks.

For a provider with a control API, run the controller on a machine outside the rental. Supply an executable adapter for a single pod. Its credentials stay on that machine.

| Adapter call | Required behavior |
|---|---|
| `current` | Read the running container's immutable image reference from the provider. Print that reference alone. |
| `replace REF` | Stop the old container, attach its original volume and settings to the replacement, and wait for the provider to report the deployment. Serialize outstanding replacements at the provider, including a request whose connection timed out. Repeating the request must be safe. |
| `healthy REF` | Wait for that running digest. Verify a heartbeat written after the replacement started, a healthy miner and the expected registration and payout on chain. Print the registered `dm1…` alone. Return a failure if the observations disagree or time out. |

```bash
bash deploy/cloud/provider-update.sh apply "$ADAPTER" "$STATE_DIR" "$TAG" "$epoch" "$RUNNING_TAG"
bash deploy/cloud/provider-update.sh recover "$ADAPTER" "$STATE_DIR" "$epoch"
```

Set `RUNNING_TAG` to the release of the healthy running digest. Before apply or recovery, refresh the revocations in the trusted checkout and obtain the current consensus epoch as above. Give each pod a persistent controller state directory. Run `recover` on controller restart. If a provider call still holds the lock, retry recovery when the call finishes. Before replacing the container, `apply` checks the running digest against its signed release and records its tag, digest and identity there. A failed candidate or a handled interruption triggers rollback. A power loss leaves the journal for recovery on the next invocation. Every rollback verifies the saved tag with `image-pin` at the supplied epoch and checks its digest before calling the adapter. A failed verification preserves the journal. For a two-line journal from an older controller, supply the independently recorded previous release tag as the last argument to `recover`. Recovery checks the restored digest and the miner's identity before clearing the journal. Keep the rental volume until you have backed up the keys and accounted for any outstanding work and stake.

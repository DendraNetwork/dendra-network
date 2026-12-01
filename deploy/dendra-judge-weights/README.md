# dendra-judge-weights on the mainnet host

The signer of the judges' weight lists (`chain/cmd/dendra-judge-weights/`) runs on the mainnet host as a systemd
service beside the node, with an hourly check of the last boundary against another node.

- `build.sh`, on the PC (from WSL): the static binary, built as the card attestor is,
  under the toolchain of `chain/go.mod`, its `.sha256`, and a copy of `install.sh`, in one folder
  (default `$HOME/dendra-build/judge-weights`). `--twice` builds again elsewhere and refuses if the bytes differ.
- `install.sh`, on the host, as root: `apply`, `check`, `remove`. It shows its plan and changes nothing without
  `--yes` (exit 3), refuses before writing anything when an input is wrong, and changes nothing on a second run.

## What `apply` reads and writes

| Input | Read from | Refused when |
|---|---|---|
| chain id, signer | `/srv/dendra/node/home/config/genesis.json` | a key given twice, no `chain_id`, no `app_state.jobs.params.judge_weights_signer` |
| gas price | the node's `app.toml`, `minimum-gas-prices` | not one positive `udndr` price (the value `dendra_host.sh` checks) |
| key | `--key`, default `/etc/dendra-service-keys/judge-weights-signer.secp256k1.hex` (`host.sh install-services`) | not root's, mode not 0600-like, folder open, a folder above it not root's alone, not 64 hex digits, inside `/srv/dendra` or `/etc/dendra-host` (links followed, on both sides) |
| binary | `--binary`, with its `.sha256`, copied once: the copy is checked and installed | not ELF, the SHA-256 differs |
| verify node | `--verify-rpc URL` or `none` | not http(s), a name without a dot, this machine's name, a name that resolves here to the loopback, or a character systemd would read |

It writes the binary in `/usr/local/lib/dendra-judge-weights/`, three units in `/etc/systemd/system/`
(`dendra-judge-weights.service`, `dendra-judge-weights-verify.service` and `.timer`), and
`/etc/dendra-judge-weights/install.conf`, after `systemd-analyze verify` accepted the units. The key is never written.

## The signer's sandbox

No account of its own (`DynamicUser`), the key handed as a systemd credential (`LoadCredential`, read by the service
as `%d/judge-weights-key`), 127.0.0.1 only (`IPAddressDeny=any`, `IPAddressAllow=127.0.0.1`), no capability, a
read-only system, a system call filter, no port of its own (`SocketBindDeny=any`). On one machine the node's RPC on `127.0.0.1:26657` is the RPC gate in front of
the access node: `dendra/ops/hote/mainnet-host/rpc-gate/allowed.go` passes every method the service calls. The verify
unit has the same sandbox, no key, and reaches the other node.

The service reads the key as systemd hands it: owned by root, mode 0400, read granted to the service's uid by an ACL
(stat then shows 0440); `keyacl_linux.go::readableByOwnerAndMe` accepts that shape and no other.

`install.sh check` compares the installed units with what it renders now, then has the installed binary compute a
plan with the key (`plan --key`, read only) through `systemd-run`, with every property of the unit's sandbox: the
node answers, the key is the genesis's signer, the chain is the genesis's. It runs the verify the same way.

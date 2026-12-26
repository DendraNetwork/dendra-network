package identity

import (
	"fmt"
	"io"
	"os"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
)

// Options are what the socle hands the identity resolution: the keys directory, the name given, the owner
// setting, and the chain the registry is read on.
type Options struct {
	KeyDir     string // the identity keys directory (/data/keys)
	KeyringDir string // the Cosmos keyring directory; "" is DefaultDir
	Given      string // the name passed in; a dm1 identifier wins over the memory
	Owner      string // the owner setting; "" lets the registry decide (DecideOwner)
	Node       string
	ChainID    string // the chain id transactions are signed for, already pinned (chaincli.PinChainID)
	Log        io.Writer
}

// Refusal is a startup refusal of the identity: Kind is keyring (the key or a key file cannot be opened,
// miner.py::_stop_on_keyring), owner (miner.py::_stop_on_owner) or vrf (the VRF key is
// neither opened nor created, miner.py::vrf_identity).
type Refusal struct {
	Kind string
	Err  error
}

func (r *Refusal) Error() string { return r.Kind + ": " + r.Err.Error() }
func (r *Refusal) Unwrap() error { return r.Err }

// DefaultKeyDir is the identity keys directory of the kit, where the miner-keys volume is mounted (run_verb.go,
// the `keydir` flag; deploy/testnet-miner/docker-compose.yml).
const DefaultKeyDir = "/data/keys"

// Opened is the identity this process runs as, resolved once: what the socle hands every task, who the
// miner is and its signers. No task reads resolved-identity again or names a key (G73 section 1.1). The
// observer mode builds none (G73 section 3.3). It replaces the Identity of step 0, which nothing read.
type Opened struct {
	ID, Address, Owner string
	KeyDir             string
	Keyring            *Keyring
	Chain              *chaincli.Chain
	Enc                *EncryptionKey
	VRF                *VRFKey
	// Resumed is true when the identity came from resolved-identity; Persisted when this start wrote it.
	Resumed, Persisted bool
}

// Signer is the relay signer of this identity: its chain, its address and its keys directory, as the
// tasks of step 0 build it (relay.go, reveal_cli.go).
func (o *Opened) Signer() *relay.Signer {
	return &relay.Signer{Chain: o.Chain, Address: o.Address, Dir: o.KeyDir}
}

// Clear wipes the secret keys.
func (o *Opened) Clear() {
	if o.Enc != nil {
		clear(o.Enc.SK)
	}
	if o.VRF != nil {
		clear(o.VRF.SK)
	}
}

// Open resolves the identity, in the order of miner.py::main before its loop: the memory of the
// identity, the keyring from the disk, the key (three states, ObtainKey), the owner mode decided before the
// alignment (DecideOwner), the alignment (Align), the memory written only after it (PersistIdentity), then
// the encryption and VRF keys under the aligned name. Nothing is registered here: Registrar and OwnerWait
// do that, in the loop. On a refusal the returned Opened holds what was resolved before it (the Python
// records the aligned identity in its state before it opens the key files). Every refusal of ObtainKey is a
// keyring refusal: among them a key absent under an identity that existed before this start
// (CauseKeyLost), and a key created whose recovery phrase could not be kept (CausePhraseNotKept), which
// stops this start before the identity is aligned, registered or written.
func Open(o Options) (*Opened, error) {
	op := &Opened{KeyDir: o.KeyDir}
	refuse := func(kind string, err error) (*Opened, error) { return op, &Refusal{kind, err} }
	if err := os.MkdirAll(o.KeyDir, 0700); err != nil {
		return refuse("keyring", Unreadable(fmt.Sprintf("%s cannot be created (%v)", o.KeyDir, err)))
	}
	memory := MigrateResolvedIdentity(o.KeyDir)
	id, resumed := Resume(memory, o.Given)
	op.Resumed = resumed
	if resumed {
		logf(o.Log, "[daemon] identity resumed from %s: %s (the name passed in, '%s', was resolved on a previous start)", memory, id, o.Given)
	}
	dir := o.KeyringDir
	if dir == "" {
		dir = DefaultDir()
	}
	kr, err := OpenKeyring(dir)
	if err != nil {
		return refuse("keyring", err)
	}
	op.Keyring = kr
	for _, w := range kr.Warnings {
		logf(o.Log, "[daemon] WARNING: %s", w)
	}
	if kr.Backend == BackendFile {
		from := "DENDRA_MINER_PASSPHRASE"
		if kr.Source == "file" {
			from = "the file " + kr.PassFile
		}
		logf(o.Log, "[daemon] keyring: encrypted (file backend, %s); passphrase read from %s.", kr.Dir, from)
	}
	addr, err := kr.ObtainKey(id, ObtainOptions{KeyDir: o.KeyDir, Log: o.Log})
	if err != nil {
		return refuse("keyring", err)
	}
	pass := ""
	if kr.Backend == BackendFile {
		pass = kr.Pass
	}
	c := &chaincli.Chain{Node: o.Node, ChainID: o.ChainID, ID: id, KeyDir: kr.Dir, Backend: kr.Backend, Pass: pass}
	op.Chain = c
	owner, err := DecideOwner(id, addr, o.Owner, func(mid string) Registration { return Registry(c, mid) }, o.Log)
	if err != nil {
		return refuse("owner", err)
	}
	id = kr.Align(id, addr, owner, o.Log)
	c.ID = id
	op.ID, op.Address, op.Owner = id, addr, owner
	if !safeName(id) {
		return refuse("keyring", Unreadable(fmt.Sprintf("the identity %q is not a safe key name", id)))
	}
	persisted, err := PersistIdentity(memory, id)
	if err != nil {
		logf(o.Log, "[daemon] WARNING: cannot persist the resolved identity to %s (%v). This miner will resolve a new identity at the next restart, losing this registration. Fix the volume before relying on it.", memory, err)
	}
	op.Persisted = persisted
	enc, err := OpenEncryptionKey(o.KeyDir, id, kr)
	if err != nil {
		return refuse("keyring", err)
	}
	if !enc.Sealed {
		why := "no passphrase was available to seal it."
		if kr.Backend == BackendTest {
			why = "the legacy keyring also stores keys unencrypted. Use " + hostcmd.Miner("keys plan "+o.KeyDir) + " to inspect the migration to encrypted storage."
		}
		logf(o.Log, "[daemon] WARNING: the encryption key %s/%s.sk is stored unencrypted (mode 0600): %s", o.KeyDir, id, why)
	}
	// The two readings of the address must agree (miner.py::main, "the keyring address changed under
	// us"): the aligned name reads back as the key the identity was resolved with.
	if st, again := kr.ReadKey(id); st != KeyPresent || again != addr {
		clear(enc.SK)
		return refuse("keyring", Unreadable(fmt.Sprintf("the saved key does not read back as the original signer (state %s). Check for a changed key volume with "+hostcmd.Docker("volume ls")+" and restore the matching backup.", st)))
	}
	v, err := OpenVRFKey(o.KeyDir, id, kr)
	if err != nil {
		clear(enc.SK)
		if CauseOf(err) != "" {
			return refuse("keyring", err)
		}
		return refuse("vrf", err)
	}
	op.Enc, op.VRF = enc, v
	return op, nil
}

// safeName is the key name rule of the miner (main.go::safeKey): a key name cannot be read as a flag.
func safeName(s string) bool {
	if s == "" || s[0] == '-' || s[0] == '_' {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

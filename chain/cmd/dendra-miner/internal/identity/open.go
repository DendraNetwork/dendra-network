package identity

import (
	"fmt"
	"io"
	"os"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
)

// Options supplies the identity, key directories, owner and chain settings.
type Options struct {
	KeyDir     string // the identity keys directory (/data/keys)
	KeyringDir string // the Cosmos keyring directory; "" is DefaultDir
	Given      string // the name passed in; a dm1 identifier wins over the memory
	Owner      string // the owner setting; "" lets the registry decide (DecideOwner)
	Node       string
	ChainID    string // the chain id transactions are signed for, already pinned (chaincli.PinChainID)
	Log        io.Writer
}

// Refusal distinguishes a locked keyring or file, an invalid owner setup and an unavailable VRF key.
type Refusal struct {
	Kind string
	Err  error
}

func (r *Refusal) Error() string { return r.Kind + ": " + r.Err.Error() }
func (r *Refusal) Unwrap() error { return r.Err }

// DefaultKeyDir is the identity keys directory of the kit, where the miner-keys volume is mounted (run_verb.go,
// the `keydir` flag; deploy/mainnet-miner/docker-compose.yml).
const DefaultKeyDir = "/data/keys"

// Opened holds the identity and keys shared by all tasks in this process.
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

// Clear wipes the secret keys.
func (o *Opened) Clear() {
	if o.Enc != nil {
		clear(o.Enc.SK)
	}
	if o.VRF != nil {
		clear(o.VRF.SK)
	}
}

// Open resolves saved identity and ownership before opening the miner's keys.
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
	// Read back the aligned name to catch a keyring change since the first address lookup.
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

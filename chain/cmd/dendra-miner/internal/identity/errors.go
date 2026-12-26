package identity

import (
	"errors"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"strings"
)

// The causes of a keyring refusal, in the words of modea/keyring.py (the `cause` of each KeyringError
// subclass), so that a reader of either implementation sees the same few words.
const (
	CauseAmbiguous            = "two keyrings"                                     // KeyringAmbiguous
	CausePassphraseMissing    = "passphrase missing"                               // PassphraseMissing
	CausePassphraseUnreadable = "passphrase unreadable"                            // PassphraseUnreadable
	CausePassphraseConflict   = "two passphrases"                                  // PassphraseConflict
	CausePassphraseRejected   = "passphrase missing or wrong"                      // PassphraseRejected
	CauseUnreadable           = "keyring unreadable"                               // KeyringUnreadable
	CauseRecoveryPending      = "an earlier recovery phrase not written down"      // RecoveryPending
	CauseAnotherKey           = "another key in the keyring, no identity resolved" // the M3 guard, Go only
	// The causes below are Go only too (G73 step 2 review, R1 and R2).
	CauseKeyLost          = "an identity resolved, its key absent"  // the M3 guard, the keyring lost
	CauseKeyDirUnwritable = "the recovery phrase cannot be kept"    // checked before a creation
	CausePhraseNotKept    = "a new key without its recovery phrase" // found after a creation
)

const secretsHint = "the kit mounts DENDRA_SECRETS_DIR from the installation's .env at /run/dendra-secrets. " +
	"Restore the keyring-passphrase file that belongs with this key volume"

// Hints, as modea/keyring.py writes them. A {word} is filled from the error (KeyringError.Fill), so that a
// command given is complete, with no value left to replace; {keydir} defaults to DefaultKeyDir.
var hints = map[string]string{
	CauseAmbiguous: "keyring-test and keyring-file both hold keys: keep the one that holds this miner's address, " +
		"move the other one out of the volume, then start again",
	CausePassphraseMissing:    "the keyring is encrypted and no passphrase was found: " + secretsHint,
	CausePassphraseUnreadable: "the passphrase file exists and cannot be used: " + secretsHint,
	CausePassphraseConflict: "the passphrase file and DENDRA_MINER_PASSPHRASE disagree: unset DENDRA_MINER_PASSPHRASE (the kit reads the " +
		"file) or make them equal",
	CausePassphraseRejected: "the passphrase given is not the one this keyring was encrypted with: restore the right " +
		"keyring-passphrase file from your backup; without it, the 24-word recovery phrase rebuilds the " +
		"key (" + hostcmd.StoppedDendrad("keys add {name} --recover --keyring-backend file --keyring-dir {keyring}") + ")",
	CauseUnreadable: "nothing was created: a key this process cannot read is never replaced by a new one",
	CauseRecoveryPending: "nothing was created. Show the kept words with " + hostcmd.Stopped("keys recovery /data/keys/"+RecoveryName) +
		", write them down, then remove the file with " + hostcmd.Stopped("keys forget-recovery /data/keys/"+RecoveryName+" --address {address} --yes") + " (the Dendra application does both while the miner runs), and start the miner again",
	CauseAnotherKey: "nothing was created. The keyring already holds another key, and no resolved-identity names the one this " +
		"miner runs as: a new key would be a new identity, while the stake stays with the key that is there. Write that " +
		"key's dm1 identifier into resolved-identity in the keys directory, or, to run a second identity on purpose, " +
		"create its key with " + hostcmd.Stopped("keys add-second --keydir {keydir} --name {name} --yes"),
	CauseKeyLost: "nothing was created. This miner already has an identity, and the keyring {keyring} does not hold its key: " +
		"the keyring was lost or emptied, or DENDRA_KEYRING_DIR names another one. A new key would be a new identity, " +
		"while the stake stays with the one registered. Restore that keyring from your backup, or rebuild the key from " +
		"its recovery phrase with " + hostcmd.StoppedDendrad("keys add {name} --recover --keyring-backend {backend} --keyring-dir {keyring}") + ", " +
		"then start again. To give that identity up and start a new one on purpose: " +
		hostcmd.Stopped("keys add-second --keydir {keydir} --name {name} --yes"),
	CauseKeyDirUnwritable: "nothing was created. A new key prints its recovery phrase once, and {keydir} cannot hold it: " +
		"make it a directory this miner can write (the kit mounts the miner-keys volume there), then start again",
	CausePhraseNotKept: "the key {name} ({address}) was created in {keyring}, and its recovery phrase is kept nowhere: dendrad " +
		"printed it once, and it could not be written to {keydir}. The key holds no funds and no stake yet. Back up " +
		"{keyring} now, the only copy of this key; fix {keydir}, then start again",
}

// KeyringError is a keyring this process cannot use: Cause names it in a few words, Why says what was read.
// Fill holds the values the hint names (name, keydir, keyring, backend, address).
type KeyringError struct {
	Cause, Why string
	Fill       map[string]string
}

func (e *KeyringError) Error() string { return e.Cause + ": " + e.Why }

// Hint says what to do.
func (e *KeyringError) Hint() string {
	h := hints[e.Cause]
	fill := map[string]string{"keydir": DefaultKeyDir}
	for k, v := range e.Fill {
		if v != "" {
			fill[k] = v
		}
	}
	for k, v := range fill {
		h = strings.ReplaceAll(h, "{"+k+"}", v)
	}
	return h
}

// Unreadable is a KeyringError of cause CauseUnreadable.
func Unreadable(why string) error { return &KeyringError{Cause: CauseUnreadable, Why: why} }

// CauseOf is the cause of a keyring refusal, or "" for another error.
func CauseOf(err error) string {
	var k *KeyringError
	if errors.As(err, &k) {
		return k.Cause
	}
	return ""
}

// OwnerError is an owner mode that cannot run as configured: nothing is renamed, created or registered
// (miner.py::OwnerModeError).
type OwnerError struct{ Why string }

func (e *OwnerError) Error() string { return e.Why }

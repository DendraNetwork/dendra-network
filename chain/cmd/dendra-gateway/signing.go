package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// commandContext is the timeout context of one command run, shared by both runners.
func commandContext(t int) (context.Context, context.CancelFunc) {
	ctx := context.Background()
	if t > 0 {
		return context.WithTimeout(ctx, time.Duration(t)*time.Second)
	}
	return context.WithCancel(ctx)
}

// Writer side of a signed relay write: turn one deposit into the headers the relay can
// verify. The relay reads exactly what is written here, so the wire format lives in one file.
//
// What travels, and what does not: the miner id, the height, the public key and the
// signature, plus the account number and the sequence, which enter the signed document and
// cannot be derived from it. The address is never sent: the relay recomputes it from the
// public key, and a value that can be recomputed is a second place to lie.
//
// No private key is read by this process: the key stays in the keyring and `dendrad tx sign`
// is asked for a signature over a document whose chain id (dendra/relay-write/v1) no chain
// accepts, so a captured signature can never be broadcast as a transaction.

const relayWriteChainID = "dendra/relay-write/v1"
const relayWriteDomain = "dendra/relay-write/v1"

// Header names of a signed write, the exact bytes the relay reads.
const (
	hdrMiner  = "X-Dendra-Miner"
	hdrHeight = "X-Dendra-Height"
	hdrPubkey = "X-Dendra-Pubkey"
	hdrSig    = "X-Dendra-Sig"
	hdrAcct   = "X-Dendra-Acct"
	hdrSeq    = "X-Dendra-Seq"
)

// canonicalRelayMessage is the exact message the signature covers:
//
//	LP(`DOMAIN`) | LP(kind) | LP(key) | LP(miner_id) | sha256(body)[32] | U64BE(height)
//
// Length prefixes, never a separator: two different writes must never produce the same
// signed message. The digest of the body, never the body, keeps the signature constant-size.
func canonicalRelayMessage(kind, key string, body []byte, minerID string, height uint64) []byte {
	lp := func(b []byte) []byte {
		out := make([]byte, 4+len(b))
		binary.BigEndian.PutUint32(out, uint32(len(b)))
		copy(out[4:], b)
		return out
	}
	digest := sha256.Sum256(body)
	out := lp([]byte(relayWriteDomain))
	out = append(out, lp([]byte(kind))...)
	out = append(out, lp([]byte(key))...)
	out = append(out, lp([]byte(minerID))...)
	out = append(out, digest[:]...)
	var h [8]byte
	binary.BigEndian.PutUint64(h[:], height)
	out = append(out, h[:]...)
	return out
}

// -- The keyring, read from the state of the disk -----------------------------------------------
// A setting could say one backend over a directory that holds the other: dendrad would look
// in a directory that holds no key, the deposit would go out unsigned, and the failure would
// surface as a refused write once the relay arms enforcement. The disk cannot disagree with
// itself.

const (
	keyringTest        = "test"
	keyringFile        = "file"
	passphraseFile     = "/run/dendra-secrets/keyring-passphrase"
	passphraseFileEnv  = "DENDRA_KEYRING_PASSPHRASE_FILE"
	passphraseEnv      = "DENDRA_MINER_PASSPHRASE"
	passphraseMinLen   = 8
	keyringStdinCopies = 2
)

type keyring struct {
	backend    string
	directory  string
	passphrase string
	hasPass    bool
}

// keyringDirDefault is the keyring directory dendrad would use: DENDRA_KEYRING_DIR, else
// DENDRA_HOME, else ~/.dendra.
func keyringDirDefault(env func(string) string) string {
	d := strings.TrimSpace(env("DENDRA_KEYRING_DIR"))
	if d == "" {
		d = strings.TrimSpace(env("DENDRA_HOME"))
	}
	if d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".dendra"
	}
	return filepath.Join(home, ".dendra")
}

// dirHolds lists the marker files of one backend directory: a directory that exists but is
// empty counts as absent, since dendrad creates the directory on an empty keyring.
func dirHolds(dir, backend string) []string {
	sub := filepath.Join(dir, map[string]string{keyringTest: "keyring-test", keyringFile: "keyring-file"}[backend])
	entries, err := os.ReadDir(sub)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		name := e.Name()
		keep := ".info"
		switch {
		case strings.HasSuffix(name, keep):
			out = append(out, name)
		case strings.HasSuffix(name, ".address"):
			out = append(out, name)
		case backend == keyringFile && name == "keyhash":
			out = append(out, name)
		}
	}
	return out
}

// resolveKeyring decides the backend from the disk and reads the passphrase. Both backends
// holding keys is a refusal: two keyrings are two possible identities, and guessing picks one.
func resolveKeyring(dir string, env func(string) string) (*keyring, error) {
	t, f := dirHolds(dir, keyringTest), dirHolds(dir, keyringFile)
	if len(t) > 0 && len(f) > 0 {
		return nil, fmt.Errorf("two keyrings: %s and %s both hold keys", filepath.Join(dir, "keyring-test"), filepath.Join(dir, "keyring-file"))
	}
	pass, source, err := readPassphrase(env)
	if err != nil {
		return nil, err
	}
	if len(f) > 0 || (len(t) == 0 && source == "file") {
		if !pass.hasPass {
			return nil, fmt.Errorf("passphrase missing: %s is encrypted and %s does not exist",
				filepath.Join(dir, "keyring-file"), pass.path)
		}
		return &keyring{backend: keyringFile, directory: dir, passphrase: pass.value, hasPass: true}, nil
	}
	return &keyring{backend: keyringTest, directory: dir, passphrase: pass.value, hasPass: pass.hasPass}, nil
}

type passphrase struct {
	value   string
	hasPass bool
	source  string // "file" | "env" | "none"
	path    string
}

// readPassphrase reads the passphrase from its file, else from the environment, else none. A
// file that exists and cannot be used is an error: reading it as none would hand an
// encrypted keyring the verdict "no key".
func readPassphrase(env func(string) string) (passphrase, string, error) {
	path := strings.TrimSpace(env(passphraseFileEnv))
	if path == "" {
		path = passphraseFile
	}
	fromEnv := env(passphraseEnv)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			if fromEnv != "" {
				return passphrase{value: fromEnv, hasPass: true, source: "env", path: path}, "env", nil
			}
			return passphrase{source: "none", path: path}, "none", nil
		}
		return passphrase{}, path, fmt.Errorf("%s exists but cannot be read (%v)", path, err)
	}
	if len(raw) > 4096 {
		return passphrase{}, path, fmt.Errorf("%s is longer than 4096 bytes: not a passphrase file", path)
	}
	value := strings.TrimRight(string(raw), "\r\n")
	if value == "" {
		return passphrase{}, path, fmt.Errorf("%s is empty", path)
	}
	if strings.ContainsAny(value, "\n\r") {
		return passphrase{}, path, fmt.Errorf("%s holds more than one line; dendrad reads one line per prompt", path)
	}
	if fromEnv != "" && fromEnv != value {
		return passphrase{}, path, fmt.Errorf("%s and %s hold different passphrases", path, passphraseEnv)
	}
	return passphrase{value: value, hasPass: true, source: "file", path: path}, "file", nil
}

func (kr *keyring) flags() []string {
	return []string{"--keyring-backend", kr.backend, "--keyring-dir", kr.directory}
}

func (kr *keyring) stdin() string {
	if kr.backend != keyringFile || !kr.hasPass {
		return ""
	}
	return strings.Repeat(kr.passphrase+"\n", keyringStdinCopies)
}

// -- The signer ----------------------------------------------------------------------------------

// relaySigner produces the headers of one signed deposit. Configured by DENDRA_SIGN_KEY, and
// off unless configured: a gateway without the variable keeps working as before. A signing
// failure never stops a deposit: it goes out unsigned and is refused only if the relay is
// armed, a visible refusal rather than a crash.
type relaySigner struct {
	keyName    string
	keyringDir string // explicit DENDRA_KEYRING_DIR, else resolved from the disk
	node       string
	env        func(string) string
	logf       func(string, ...any)

	address string
	acctNum string
	seq     string
	cached  bool

	// state is "" when signing works or was never tried, "absent" when the chain holds no
	// account for the address yet (a first start, before the first credit; it ends by
	// itself), "failed" for everything else. Each change is logged once.
	state string
}

func newRelaySigner(keyName, keyringDir, node string, env func(string) string, logf func(string, ...any)) *relaySigner {
	return &relaySigner{keyName: keyName, keyringDir: keyringDir, node: node, env: env, logf: logf}
}

var reAccountNotFound = regexp.MustCompile(`code = NotFound[^\n]*\baccount\s+\S+\s+not found`)

// runOutput runs one dendrad call and returns its output, stdout then stderr. A non-zero
// exit is an error whose classification reads the whole output: the caller classifies it.
func (s *relaySigner) runOutput(argv []string, stdinText string) (string, error) {
	out, err := runStdin(argv, stdinText, 60)
	if err != nil {
		head := strings.Join(argv[:min(3, len(argv))], " ")
		cause := keyringExplain(out)
		if cause == "" {
			cause = keyringLastLine(out)
		}
		return out, fmt.Errorf("%s -> exit %d: %s", head, exitCode(err), clip(cause, 300))
	}
	return out, nil
}

func exitCode(err error) int {
	if ee, ok := err.(*execExitError); ok {
		return ee.code
	}
	return 1
}

// execExitError carries the exit status of a dendrad call that ran and failed.
type execExitError struct{ code int }

func (e *execExitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

// runStdin runs one command with stdin (the keyring passphrase reads it, one line per
// prompt), returning stdout then stderr combined and an error for a non-zero exit or a call
// that could not start.
func runStdin(argv []string, stdinText string, t int) (string, error) {
	ctx, cancel := commandContext(t)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin = strings.NewReader(stdinText)
	out, err := cmd.CombinedOutput()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), &execExitError{code: ee.ExitCode()}
		}
		return string(out), err
	}
	return string(out), nil
}

func keyringExplain(text string) string {
	if strings.Contains(text, "password must be at least") {
		return fmt.Sprintf("the keyring passphrase is shorter than the %d characters dendrad requires", passphraseMinLen)
	}
	if strings.Contains(text, "too many failed passphrase attempts") || strings.Contains(text, "incorrect passphrase") {
		return "the keyring passphrase is missing or wrong (dendrad says 'too many failed passphrase attempts', " +
			"and prints it as 'not a valid name or address': the key is there, the passphrase does not open it)"
	}
	return ""
}

func keyringLastLine(text string) string {
	var lines, keep []string
	for _, ln := range strings.Split(text, "\n") {
		s := strings.TrimSpace(ln)
		if s == "" {
			continue
		}
		lines = append(lines, s)
		skip := strings.HasPrefix(s, "Usage:") || strings.HasPrefix(s, "Flags:") ||
			strings.HasPrefix(s, "Global Flags:") || strings.HasPrefix(s, "-") ||
			strings.HasPrefix(s, "dendrad ")
		if !skip {
			keep = append(keep, s)
		}
	}
	if len(keep) == 0 {
		keep = lines
	}
	if len(keep) == 0 {
		return ""
	}
	return clip(keep[len(keep)-1], 300)
}

// kr resolves the keyring once per call: explicit backend flags when the environment named a
// directory, disk state otherwise.
func (s *relaySigner) kr() (*keyring, error) {
	dir := s.keyringDir
	if dir == "" {
		dir = keyringDirDefault(s.env)
	}
	return resolveKeyring(dir, s.env)
}

// addressFromKey derives the address of the signing key. A caller that had to supply both a
// key name and its address could supply a mismatched pair; one input cannot disagree with
// itself.
func (s *relaySigner) addressFromKey() (string, error) {
	kr, err := s.kr()
	if err != nil {
		return "", fmt.Errorf("%v", err)
	}
	argv := append([]string{"dendrad", "keys", "show", s.keyName, "-a"}, kr.flags()...)
	out, err := s.runOutput(argv, kr.stdin())
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// accountNumberAndSequence reads the pair for an address. The asymmetry is the point:
// account_number absent is an error (the chain has never seen the account; inventing 0 would
// build a document for a different account), sequence absent is 0 (the zero of its type, and
// it enters the signed document, so a wrong value authenticates its own refusal).
func (s *relaySigner) accountNumberAndSequence(address string) (string, string, error) {
	argv := []string{"dendrad", "query", "auth", "account", address, "--output", "json"}
	if s.node != "" {
		argv = append(argv, "--node", s.node)
	}
	out, err := s.runOutput(argv, "")
	if err != nil {
		if reAccountNotFound.MatchString(out) {
			return "", "", fmt.Errorf("the chain holds no account for %s yet: an address becomes an account with its "+
				"first credit (the faucet's drip, for a new miner)", address)
		}
		return "", "", err
	}
	// Numbers stay json.Number: a module account's number is a bare JSON number, and a float holds 53 bits.
	var doc map[string]any
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(out)))
	dec.UseNumber()
	if dec.Decode(&doc) != nil {
		return "", "", fmt.Errorf("the account answer is not JSON")
	}
	account := doc
	if v, ok := doc["account"].(map[string]any); ok {
		account = v
	}
	for _, key := range []string{"value", "base_account"} {
		if v, ok := account[key].(map[string]any); ok {
			account = v
		}
	}
	raw, has := account["account_number"]
	if !has || raw == nil {
		return "", "", fmt.Errorf("account %s carries no account_number. The chain has never seen this account: fund it, then sign.", address)
	}
	// Both are uint64 on the chain, and the SDK sets the top bit of every number it draws
	// (x/auth/types/account_id.go::GenerateID): every account born after genesis is above the int64 range.
	an, ok := accountUint(raw)
	if !ok {
		return "", "", fmt.Errorf("account %s carries an unreadable account_number (%v)", address, raw)
	}
	seq := uint64(0)
	if v, has := account["sequence"]; has {
		if seq, ok = accountUint(v); !ok {
			return "", "", fmt.Errorf("account %s carries an unreadable sequence (%v)", address, v)
		}
	}
	return strconv.FormatUint(an, 10), strconv.FormatUint(seq, 10), nil
}

// accountUint reads an account's number or sequence: decimal digits, as a string or a json.Number, within uint64.
func accountUint(v any) (uint64, bool) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case json.Number:
		s = string(x)
	default:
		return 0, false
	}
	if !reDigits.MatchString(s) {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}

// signDocJSON is the transaction `dendrad tx sign` is asked to sign for one write: a
// self-transfer of 1 udndr whose memo is the digest of the canonical message, under a chain
// id no chain accepts.
type signDocJSON struct {
	Body struct {
		Messages                    []map[string]any `json:"messages"`
		Memo                        string           `json:"memo"`
		TimeoutHeight               string           `json:"timeout_height"`
		ExtensionOptions            []any            `json:"extension_options"`
		NonCriticalExtensionOptions []any            `json:"non_critical_extension_options"`
	} `json:"body"`
	AuthInfo struct {
		SignerInfos []any `json:"signer_infos"`
		Fee         struct {
			Amount   []any  `json:"amount"`
			GasLimit string `json:"gas_limit"`
			Payer    string `json:"payer"`
			Granter  string `json:"granter"`
		} `json:"fee"`
	} `json:"auth_info"`
	Signatures []any `json:"signatures"`
}

func (s *relaySigner) buildDocument(kind, key string, body []byte, minerID string, height uint64, address string) []byte {
	digest := sha256.Sum256(canonicalRelayMessage(kind, key, body, minerID, height))
	var doc signDocJSON
	doc.Body.Messages = []map[string]any{{
		"@type":        "/cosmos.bank.v1beta1.MsgSend",
		"from_address": address,
		"to_address":   address,
		"amount":       []map[string]string{{"denom": "udndr", "amount": "1"}},
	}}
	doc.Body.Memo = hex.EncodeToString(digest[:])
	doc.Body.TimeoutHeight = "0"
	doc.Body.ExtensionOptions = []any{}
	doc.Body.NonCriticalExtensionOptions = []any{}
	doc.AuthInfo.SignerInfos = []any{}
	doc.AuthInfo.Fee.Amount = []any{}
	doc.AuthInfo.Fee.GasLimit = "200000"
	doc.AuthInfo.Fee.Payer = ""
	doc.AuthInfo.Fee.Granter = ""
	doc.Signatures = []any{}
	out, err := json.Marshal(doc)
	if err != nil {
		return []byte("{}")
	}
	return out
}

// headers produces the headers of one signed deposit over the exact bytes that will be sent.
// "Exact" is the contract: the signature covers a digest of the body, so a body
// re-serialised between signing and sending is a different body, and the relay refuses it.
// The empty map means signing is off or failed, and the deposit goes out unsigned.
func (s *relaySigner) headers(kind, key string, body []byte, minerID string, height uint64) map[string]string {
	if s.keyName == "" {
		return map[string]string{}
	}
	if !s.cached {
		addr, err := s.addressFromKey()
		if err != nil {
			s.fail(err, kind)
			return map[string]string{}
		}
		an, seq, err := s.accountNumberAndSequence(addr)
		if err != nil {
			s.fail(err, kind)
			return map[string]string{}
		}
		s.address, s.acctNum, s.seq = addr, an, seq
		s.cached = true
	}
	kr, err := s.kr()
	if err != nil {
		s.fail(err, kind)
		return map[string]string{}
	}
	doc := s.buildDocument(kind, key, body, minerID, height, s.address)
	tmp, err := os.CreateTemp("", "dendra-sign-*.json")
	if err != nil {
		s.fail(err, kind)
		return map[string]string{}
	}
	path := tmp.Name()
	defer os.Remove(path)
	if _, err := tmp.Write(doc); err != nil {
		tmp.Close()
		s.fail(err, kind)
		return map[string]string{}
	}
	if err := tmp.Close(); err != nil {
		s.fail(err, kind)
		return map[string]string{}
	}
	argv := []string{"dendrad", "tx", "sign", path, "--from", s.keyName,
		"--chain-id", relayWriteChainID, "--sign-mode", "amino-json", "--offline",
		"--account-number", s.acctNum, "--sequence", s.seq}
	argv = append(argv, kr.flags()...)
	argv = append(argv, "--output", "json")
	out, err := s.runOutput(argv, kr.stdin())
	if err != nil {
		s.fail(err, kind)
		return map[string]string{}
	}
	var signed map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &signed) != nil {
		s.fail(fmt.Errorf("the sign answer is not JSON"), kind)
		return map[string]string{}
	}
	h, err := headersFromSigned(signed, minerID, height, s.acctNum, s.seq)
	if err != nil {
		s.fail(err, kind)
		return map[string]string{}
	}
	if s.state != "" {
		s.logf("deposits are signed again (signing key %s): the earlier %s is over.", s.keyName,
			map[string]string{"absent": "missing account", "failed": "signing failure"}[s.state])
		s.state = ""
	}
	return h
}

// fail records and logs one signing failure, once per change of state. A deposit goes out
// unsigned rather than stopping the miner, and the fallback is never silent.
func (s *relaySigner) fail(err error, kind string) {
	state := "failed"
	if strings.Contains(err.Error(), "holds no account for") {
		state = "absent"
	}
	if s.state == state {
		return
	}
	s.state = state
	if state == "absent" {
		s.logf("deposit sent unsigned for now: %v. Nothing is wrong with this gateway's keys; "+
			"signing resumes by itself once the account exists, and a line says so.", err)
		return
	}
	s.logf("cannot sign deposits (%v) -> sending them unsigned. They will be refused as soon as the relay requires signatures.", err)
}

// headersFromSigned extracts the headers from the JSON `dendrad tx sign` produced, refusing
// anything that is not exactly one amino-json signer of the right shapes.
func headersFromSigned(signed map[string]any, minerID string, height uint64, acctNum, seq string) (map[string]string, error) {
	auth, ok := signed["auth_info"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected structure: no auth_info")
	}
	infos, ok := auth["signer_infos"].([]any)
	if !ok {
		return nil, fmt.Errorf("unexpected structure: no signer_infos")
	}
	sigs, ok := signed["signatures"].([]any)
	if !ok {
		return nil, fmt.Errorf("unexpected structure: no signatures")
	}
	if len(infos) != 1 || len(sigs) != 1 {
		return nil, fmt.Errorf("%d signer(s) and %d signature(s) - exactly 1 and 1 required", len(infos), len(sigs))
	}
	si, ok := infos[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected structure: the signer info is not an object")
	}
	mode := ""
	if mi, ok := si["mode_info"].(map[string]any); ok {
		if single, ok := mi["single"].(map[string]any); ok {
			mode, _ = single["mode"].(string)
		}
	}
	if mode != "SIGN_MODE_LEGACY_AMINO_JSON" {
		return nil, fmt.Errorf("mode %q - only SIGN_MODE_LEGACY_AMINO_JSON is verifiable without a Cosmos stack", mode)
	}
	pubDoc, _ := si["public_key"].(map[string]any)
	if pubDoc == nil {
		return nil, fmt.Errorf("unexpected structure: no public_key")
	}
	pubB64, _ := pubDoc["key"].(string)
	sigB64, _ := sigs[0].(string)
	pub, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil {
		return nil, fmt.Errorf("key or signature is not base64")
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		return nil, fmt.Errorf("key or signature is not base64")
	}
	if len(pub) != 33 {
		return nil, fmt.Errorf("public key of %d bytes, 33 expected (compressed secp256k1)", len(pub))
	}
	if len(sig) != 64 {
		return nil, fmt.Errorf("signature of %d bytes, 64 expected - a Cosmos signature is a compact r||s, not DER", len(sig))
	}
	return map[string]string{
		hdrMiner:  minerID,
		hdrHeight: fmt.Sprintf("%d", height),
		hdrPubkey: base64.StdEncoding.EncodeToString(pub),
		hdrSig:    base64.StdEncoding.EncodeToString(sig),
		hdrAcct:   acctNum,
		hdrSeq:    seq,
	}, nil
}

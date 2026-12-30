package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig"
)

// G102: a network file's signature has three readers, the miner's (internal/netsig::Verify), this tool's
// (network.go::verifyNetworkFile) and ssh-keygen -Y verify over network payload. Each case of the corpus is
// answered by all three, and the answers must be the same, accept or refuse.

const netDecl = "chain_id=dendra-9\nnode=tcp://node.invalid:26657\nrelay=https://relay.invalid\n"

type netCase struct {
	name    string
	signers string // the signers file
	network string // the network the file is read as
	content []byte // the file's bytes
	sig     []byte // the armored signature
	want    bool
	keygen  bool // ssh-keygen answers this case (false: a rule of the strict reader ssh-keygen does not share)
}

func networkCorpus(t *testing.T, dir string) []netCase {
	t.Helper()
	k := newTestKey(t, dir, "net")
	other := newTestKey(t, dir, "other")
	allowed := signersLine("p@x", "git,dendra-release,"+nsNetwork, k)
	payload, err := netsig.Payload("net9", []byte(netDecl))
	if err != nil {
		t.Fatal(err)
	}
	good, err := netsig.Sign(k.Priv, "net9", []byte(netDecl))
	if err != nil {
		t.Fatal(err)
	}
	// One made by this tool's signer over the same payload, one under the release namespace, one by another key.
	blob, _ := signSSHSig(k.Priv, nsNetwork, payload)
	mine := armorSSHSig(blob)
	blob, _ = signSSHSig(k.Priv, nsRelease, payload)
	release := armorSSHSig(blob)
	theirs, _ := netsig.Sign(other.Priv, "net9", []byte(netDecl))
	// ssh-keygen's own signature of the payload.
	pf := filepath.Join(dir, "payload")
	if err := os.WriteFile(pf, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	var keygen []byte
	if _, err := run(t, dir, nil, "ssh-keygen", "-q", "-Y", "sign", "-f", k.File, "-n", nsNetwork, pf); err == nil {
		keygen, _ = os.ReadFile(pf + ".sig")
	}
	crlf := bytes.ReplaceAll(good, []byte("\n"), []byte("\r\n"))
	changed := []byte(strings.Replace(netDecl, "relay.invalid", "relay.evil.invalid", 1))
	cs := []netCase{
		{"good", allowed, "net9", []byte(netDecl), good, true, true},
		{"signed by this tool's signer", allowed, "net9", []byte(netDecl), mine, true, true},
		{"read as another network", allowed, "mainnet", []byte(netDecl), good, false, true},
		{"changed file", allowed, "net9", changed, good, false, true},
		{"release namespace", allowed, "net9", []byte(netDecl), release, false, true},
		{"another key", allowed, "net9", []byte(netDecl), theirs, false, true},
		{"key allowed for releases only", signersLine("p@x", "git,dendra-release", k), "net9", []byte(netDecl), good, false, true},
		{"key line without namespaces allows all", signersLine("p@x", "", k), "net9", []byte(netDecl), good, true, true},
		{"text after the signature", allowed, "net9", []byte(netDecl), append(append([]byte{}, good...), "x\n"...), false, false},
		{"signature in CRLF", allowed, "net9", []byte(netDecl), crlf, false, false},
		{"wildcard principal", strings.Replace(allowed, "p@x", "*", 1), "net9", []byte(netDecl), good, false, false},
		{"empty signers file", "# none\n", "net9", []byte(netDecl), good, false, false},
		{"oversized signature", allowed, "net9", []byte(netDecl), bytes.Repeat([]byte("a"), netsig.MaxSigBytes+1), false, false},
	}
	if keygen != nil {
		cs = append(cs, netCase{"made by ssh-keygen", allowed, "net9", []byte(netDecl), keygen, true, true})
	} else {
		t.Log("blind spot: ssh-keygen did not sign, its signature is not in the corpus")
	}
	return cs
}

// A signature under another namespace is refused by both readers for its namespace, before its bytes are checked:
// the signature binds its namespace anyway, and this reason is what makes the first check visible.
func TestNetworkSignatureOfAnotherNamespaceIsNamed(t *testing.T) {
	dir := t.TempDir()
	k := newTestKey(t, dir, "net")
	signers := signersLine("p@x", "git,dendra-release,"+nsNetwork, k)
	payload, _ := netsig.Payload("net9", []byte(netDecl))
	blob, _ := signSSHSig(k.Priv, nsRelease, payload)
	sig := armorSSHSig(blob)
	_, merr := netsig.Verify([]byte(signers), "net9", []byte(netDecl), sig)
	_, uerr := verifyNetworkFile([]byte(signers), "net9", []byte(netDecl), sig)
	for _, err := range []error{merr, uerr} {
		if err == nil || !strings.Contains(err.Error(), "signed under the namespace") {
			t.Fatalf("miner %v, updater %v: want both to name the namespace", merr, uerr)
		}
	}
}

func TestNetworkSignatureThreeReaders(t *testing.T) {
	dir := t.TempDir()
	haveKeygen := true
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		haveKeygen = false
		t.Log("blind spot: ssh-keygen is not installed, the third reader is not measured")
	}
	for _, c := range networkCorpus(t, dir) {
		_, merr := netsig.Verify([]byte(c.signers), c.network, c.content, c.sig)
		_, uerr := verifyNetworkFile([]byte(c.signers), c.network, c.content, c.sig)
		if (merr == nil) != c.want || (uerr == nil) != c.want {
			t.Errorf("%s: miner %v, updater %v, want accepted=%v", c.name, merr, uerr, c.want)
		}
		if !haveKeygen || !c.keygen {
			continue
		}
		sf, af := filepath.Join(dir, "case.sig"), filepath.Join(dir, "case.allowed")
		if err := os.WriteFile(sf, c.sig, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(af, []byte(c.signers+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		payload, err := netsig.Payload(c.network, c.content)
		if err != nil {
			t.Fatal(err)
		}
		_, kerr := run(t, dir, payload, "ssh-keygen", "-Y", "verify", "-f", af, "-I", "p@x", "-n", nsNetwork, "-s", sf)
		if (kerr == nil) != c.want {
			t.Errorf("%s: ssh-keygen %v, want accepted=%v", c.name, kerr, c.want)
		}
	}
}

// The verb: payload prints the framed text, verify answers 0, 2 or 3.
func TestNetworkVerb(t *testing.T) {
	dir := t.TempDir()
	k := newTestKey(t, dir, "net")
	nets := filepath.Join(dir, "networks")
	if err := os.MkdirAll(nets, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(nets, "net9.conf")
	if err := os.WriteFile(file, []byte(netDecl), 0o644); err != nil {
		t.Fatal(err)
	}
	signers := filepath.Join(dir, "RELEASE_SIGNERS")
	if err := os.WriteFile(signers, []byte(signersLine("p@x", nsNetwork, k)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	verb := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := networkVerb(args, &out, &errb)
		return code, out.String(), errb.String()
	}
	code, out, _ := verb("payload", file)
	want, _ := netsig.Payload("net9", []byte(netDecl))
	if code != codeOK || out != string(want) {
		t.Fatalf("payload: %d %q", code, out)
	}
	if code, _, e := verb("verify", "--signers", signers, file); code != codeRefused || !strings.Contains(e, "not signed") {
		t.Fatalf("unsigned: %d %s", code, e)
	}
	sig, _ := netsig.Sign(k.Priv, "net9", []byte(netDecl))
	if err := os.WriteFile(file+netsig.SigSuffix, sig, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, e := verb("verify", "--signers", signers, file); code != codeOK || !strings.Contains(out, "principal=p@x") {
		t.Fatalf("signed: %d %q %s", code, out, e)
	}
	kit := filepath.Join(dir, "kit")
	if err := os.MkdirAll(filepath.Join(kit, "docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := verb("verify", "--kit", kit, file); code != codeUnmeasured {
		t.Fatalf("a kit without signers: %d, want not measured", code)
	}
	if err := os.WriteFile(file, []byte(netDecl+"# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, e := verb("verify", "--signers", signers, file); code != codeRefused || !strings.Contains(e, "does not verify") {
		t.Fatalf("changed: %d %s", code, e)
	}
	// A signature over its bound is refused, not "not measured" (relecture-g102.md, C4).
	if err := os.WriteFile(file+netsig.SigSuffix, bytes.Repeat([]byte("a"), netsig.MaxSigBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, e := verb("verify", "--signers", signers, file); code != codeRefused || !strings.Contains(e, "exceeds") {
		t.Fatalf("oversized signature: %d %s", code, e)
	}
	for _, bad := range [][]string{{}, {"verify", file}, {"verify", "--signers", signers}, {"payload"}, {"sign", file},
		{"verify", "--signers", signers, filepath.Join(nets, "net9.txt")}} {
		if code, _, _ := verb(bad...); code != codeRefused {
			t.Fatalf("%v: %d, want refused", bad, code)
		}
	}
}

func TestCheckpointPayload(t *testing.T) {
	for _, name := range []string{"mainnet-checkpoint", strings.Repeat("a", 50) + "-checkpoint", strings.Repeat("a", 51) + "-checkpoint", strings.Repeat("x", 51)} {
		path := filepath.Join(t.TempDir(), name+".conf")
		if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		var out, why bytes.Buffer
		rc := networkVerb([]string{"payload", path}, &out, &why)
		want := len(strings.TrimSuffix(name, "-checkpoint")) <= 50
		if (rc == 0) != want || want && !strings.HasSuffix(out.String(), "name="+name+"\n{}") {
			t.Errorf("%s: %d %q %s", name, rc, out.String(), why.String())
		}
	}
}

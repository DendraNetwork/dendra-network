package config

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// everyCapability is docker's name for the whole set of capabilities.
const everyCapability = "ALL"

// These tests hold the installer to one miner, one wallet: a wallet is required (R257), the wallet
// owns the miner unless --owner names another, --wallet new makes one on an interactive terminal only and never on a
// rented host, and the line that makes it gives the container this terminal and nothing else.

// installerWallet is a wallet the chain records, of a key (20 bytes): it can own the miner and be paid.
func installerWallet(t *testing.T) string {
	t.Helper()
	return encodeAddr(t, "dendra", bytes.Repeat([]byte{7}, 20))
}

const installerImage = "registry.example.invalid/dendra/miner-go@sha256:"

// Without --wallet, --owner or DENDRA_PAYOUT_ADDRESS the installer refuses, on mainnet, before
// it writes anything (R257).
func TestInstallerRefusesWithoutAWallet(t *testing.T) {
	installerNeedBash(t)
	tr := newInstallerTree(t, validDeclaration("dendra-guard-test"))
	for _, network := range []string{"mainnet"} {
		dir := filepath.Join(t.TempDir(), "inst")
		rc, _, stderr := runEnv(t, tr, nil, "--network", network, "--image", installerImage+installerDigest,
			"--model", "testmodel:1b", "--judge", "off", "--dir", dir, "--yes")
		if rc != 2 || !strings.Contains(stderr, "a wallet is required (one miner, one wallet)") {
			t.Fatalf("%s: exit %d, want the R257 refusal: %s", network, rc, stderr)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("%s: the refusal wrote %s", network, dir)
		}
	}
}

// This machine's key registers the miner by default (R273, R278), so a derived account (32 bytes), which can be paid
// but cannot sign, is accepted as the wallet alone. In the owner mode (--owner-signs) the wallet owns the miner
// without --owner: a derived account is then refused as owner, and accepted with an --owner beside it.
func TestInstallerOwnerIsTheWallet(t *testing.T) {
	installerNeedBash(t)
	tr := newInstallerTree(t, validDeclaration("dendra-guard-test"))
	derived := encodeAddr(t, "dendra", bytes.Repeat([]byte{9}, 32))
	base := []string{"--network", "mainnet", "--model", "testmodel:1b", "--judge", "off"}
	rc, stdout, stderr := runEnv(t, tr, nil, append(base, "--dir", filepath.Join(t.TempDir(), "x"), "--wallet", derived)...)
	if rc != 0 || !strings.Contains(stdout+stderr, "paid to          "+derived+" (from --wallet)") || strings.Contains(stdout+stderr, "owner            ") {
		t.Fatalf("a derived wallet, this machine registering: exit %d:\n%s%s", rc, stdout, stderr)
	}
	base = append(base, "--owner-signs")
	rc, _, stderr = runEnv(t, tr, nil, append(base, "--dir", filepath.Join(t.TempDir(), "x"), "--wallet", derived)...)
	if rc != 2 || !strings.Contains(stderr, "derived account, which cannot sign the registration") {
		t.Fatalf("a derived wallet as owner: exit %d: %s", rc, stderr)
	}
	rc, stdout, stderr = runEnv(t, tr, nil, append(base, "--dir", filepath.Join(t.TempDir(), "x"), "--wallet", derived, "--owner", installerWallet(t))...)
	if rc != 0 || !strings.Contains(stdout+stderr, "owner            "+installerWallet(t)+" (from --owner)") {
		t.Fatalf("a derived wallet with an owner: exit %d:\n%s%s", rc, stdout, stderr)
	}
	rc, stdout, stderr = runEnv(t, tr, nil, append(base, "--dir", filepath.Join(t.TempDir(), "x"), "--wallet", installerWallet(t))...)
	if rc != 0 || !strings.Contains(stdout+stderr, "owner            "+installerWallet(t)+" (from the wallet (--wallet))") {
		t.Fatalf("the plan does not name the wallet as owner: exit %d:\n%s%s", rc, stdout, stderr)
	}
}

// --wallet new is refused beside --owner, on a rented host (DENDRA_RENTED_HOST, any value but 0), and without an
// interactive terminal; DENDRA_RENTED_HOST=0 is not a rented host.
func TestInstallerWalletNewRefusals(t *testing.T) {
	installerNeedBash(t)
	tr := newInstallerTree(t, validDeclaration("dendra-guard-test"))
	base := []string{"--network", "mainnet", "--model", "testmodel:1b", "--judge", "off", "--wallet", "new"}
	cases := []struct {
		name string
		env  []string
		args []string
		want string
	}{
		{"owner", nil, []string{"--owner", installerWallet(t)}, "--owner is not given with it"},
		{"rented", []string{"DENDRA_RENTED_HOST=1"}, nil, "--wallet new is refused on a rented host (DENDRA_RENTED_HOST is set)"},
		{"rented-yes", []string{"DENDRA_RENTED_HOST=yes"}, nil, "--wallet new is refused on a rented host"},
		{"not-rented", []string{"DENDRA_RENTED_HOST=0"}, nil, "--wallet new needs an interactive terminal"},
		{"pipe", nil, nil, "--wallet new needs an interactive terminal"},
	}
	for _, c := range cases {
		dir := filepath.Join(t.TempDir(), "x")
		rc, stdout, stderr := runEnv(t, tr, c.env, append(append(append([]string{}, base...), "--dir", dir, "--yes"), c.args...)...)
		if rc != 2 || !strings.Contains(stderr, c.want) {
			t.Fatalf("%s: exit %d, want %q:\n%s%s", c.name, rc, c.want, stdout, stderr)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("%s: the refusal wrote %s", c.name, dir)
		}
	}
}

// A rented host's flag reaches the miner: the installer writes it into the .env, which the compose file passes to the
// miner (DENDRA_RENTED_HOST), and writes nothing of it on a host that is not flagged.
func TestInstallerPassesTheRentedFlag(t *testing.T) {
	installerNeedBash(t)
	tr := newInstallerTree(t, validDeclaration("dendra-guard-test"))
	for _, c := range []struct {
		env  []string
		want bool
	}{{[]string{"DENDRA_RENTED_HOST=1"}, true}, {nil, false}, {[]string{"DENDRA_RENTED_HOST=0"}, false}} {
		dir := filepath.Join(t.TempDir(), "inst")
		rc, _, stderr := runEnv(t, tr, c.env, "--network", "mainnet", "--model", "testmodel:1b",
			"--judge", "off", "--dir", dir, "--yes", "--wallet", installerWallet(t))
		if rc != 0 {
			t.Fatalf("%v: exit %d: %s", c.env, rc, stderr)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "dendra-guard-test", ".env"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(raw), "\nDENDRA_RENTED_HOST=1\n"); got != c.want {
			t.Fatalf("%v: the .env carries the flag: %v, want %v:\n%s", c.env, got, c.want, raw)
		}
	}
	compose, err := os.ReadFile(filepath.Join(installerRoot(t), "deploy", "mainnet-miner", "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(compose), `DENDRA_RENTED_HOST: "${DENDRA_RENTED_HOST:-0}"`) {
		t.Fatal("the compose file does not pass DENDRA_RENTED_HOST to the miner")
	}
}

// The pod image and the HiveOS package set the flag as they ship: the variable and the file in the image, the
// variable in the package's environment.
func TestRentedImagesSetTheFlag(t *testing.T) {
	repo := installerRoot(t)
	read := func(rel string) string {
		raw, err := os.ReadFile(filepath.Join(repo, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	cloud := read("docker/Dockerfile.cloud")
	// The image sets the variable in an ENV instruction, alone or among other assignments on the same line, and
	// leaves the marker file read-only.
	sets := false
	for line := range strings.Lines(cloud) {
		if strings.HasPrefix(line, "ENV ") && slices.Contains(strings.Fields(line), "DENDRA_RENTED_HOST=1") {
			sets = true
		}
	}
	if !sets {
		t.Fatal("docker/Dockerfile.cloud does not set DENDRA_RENTED_HOST=1 in an ENV instruction")
	}
	if !strings.Contains(cloud, "touch /etc/dendra/rented-host && chmod 0444 /etc/dendra/rented-host") {
		t.Fatal("docker/Dockerfile.cloud does not leave /etc/dendra/rented-host read-only")
	}
	hive := read("deploy/hiveos/dendra/h-run.sh")
	if !regexp.MustCompile(`(?m)^ENVV=.*DENDRA_RENTED_HOST=1`).MatchString(hive) {
		t.Fatal("deploy/hiveos/dendra/h-run.sh does not set DENDRA_RENTED_HOST=1 in the miner's environment")
	}
	// The rig keeps the flag for a run by hand from its shell too, which does not get the package's environment.
	if !regexp.MustCompile(`(?m)^\( umask 022; mkdir -p /etc/dendra && : > /etc/dendra/rented-host && chmod 0444 /etc/dendra/rented-host \)`).MatchString(hive) {
		t.Fatal("deploy/hiveos/dendra/h-run.sh does not leave /etc/dendra/rented-host on the rig")
	}
}

// installerFunction extracts a shell function of install.sh as it ships, from its name to its closing brace.
func installerFunction(t *testing.T, name string) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(installerRoot(t), "deploy", "mainnet-miner", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?ms)^` + regexp.QuoteMeta(name) + `\(\)\{\n.*?\n\}\n`).Find(src)
	if m == nil {
		t.Fatalf("install.sh has no function %s", name)
	}
	return string(m)
}

// fakeWalletDocker records each docker call, one argument per line, and plays the image's wallet create: it writes
// the address to the directory mounted on /out.
const fakeWalletDocker = `#!/bin/bash
{ printf 'docker'; printf ' [%s]' "$@"; printf '\n'; } >> "$CALLS"
case "$*" in
  *nvidia-smi*) echo 'GPU 0: Fixture Card (UUID: GPU-0)' ;;
  "context inspect "*) echo unix:///var/run/docker.sock ;;
  "info "*DriverStatus*) echo null ;;
  "info "*) echo "$HOME" ;;
  *" probe --daily-budget "*) cat >/dev/null; echo text-12gb ;;
esac
if [ "${1:-}" = run ] && [ "${@: -3:1}" = create ]; then
  prev=""
  for a in "$@"; do
    [ "$prev" = -v ] && printf '%s\n' "$FAKE_ADDRESS" > "${a%%:/out}/address"
    prev="$a"
  done
fi
exit 0
`

// The line that makes the wallet, run as it ships: the container gets this terminal (-it), no log (--log-driver
// none), no network, a read-only root and no capability, the rented flag, a Go scheduler budget, and one mount
// for the address. The argument list is compared whole, so that a flag added or dropped is seen.
func TestInstallerWalletNewIsTheTerminalOnly(t *testing.T) {
	bash := installerNeedBash(t)
	tr := newInstallerTree(t, validDeclaration("dendra-guard-test"))
	if err := os.WriteFile(filepath.Join(tr.bin, "docker"), []byte(fakeWalletDocker), 0o755); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	script := filepath.Join(t.TempDir(), "create.sh")
	body := "set -eu\nIMAGE=" + installerImage + installerDigest + "\n" + installerFunction(t, "wallet_create") + "wallet_create \"$1\"\n"
	if err := os.WriteFile(script, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, script, out)
	cmd.Env = []string{"PATH=" + tr.bin + ":" + os.Getenv("PATH"), "CALLS=" + tr.calls, "FAKE_ADDRESS=" + installerWallet(t)}
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wallet_create: %v: %s", err, b)
	}
	want := "docker [run] [--rm] [-it] [--log-driver] [none] [--network] [none] [--ulimit] [memlock=-1:-1] [--read-only] [--cap-drop] [" + everyCapability + "]" +
		" [--security-opt] [no-new-privileges] [-u] [1000:" + strconv.Itoa(os.Getgid()) + "] [-e] [DENDRA_RENTED_HOST] [-e] [GOMAXPROCS=4]" +
		" [-v] [" + out + ":/out] [" + installerImage + installerDigest + "] [wallet] [create] [--address-out] [/out/address]\n"
	calls, err := os.ReadFile(tr.calls)
	if err != nil {
		t.Fatal(err)
	}
	if string(calls) != want {
		t.Fatalf("wallet_create runs\n%s\nwant\n%s", calls, want)
	}
	if got, _ := os.ReadFile(filepath.Join(out, "address")); strings.TrimSpace(string(got)) != installerWallet(t) {
		t.Fatalf("the fake image did not write the address: %q", got)
	}
}

// --wallet new on a terminal, end to end with a fake image: the wallet the image made is paid and owns nothing (this
// machine's key registers the miner, R273), the temporary directory is gone, and the closing message names sweep
// and wallet recover, never wallet sign: the wallet signs nothing in this mode. The terminal is a
// pseudo-terminal from script(1); without it the case skips and says so.
func TestInstallerWalletNewOnATerminal(t *testing.T) {
	installerNeedBash(t)
	scriptBin, err := exec.LookPath("script")
	if err != nil {
		t.Skip("script(1) is not available: --wallet new on a terminal is not measured here")
	}
	tr := newInstallerTree(t, validDeclaration("dendra-guard-test"))
	if err := os.WriteFile(filepath.Join(tr.bin, "docker"), []byte(fakeWalletDocker), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "inst")
	tmp := t.TempDir()
	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	line := "bash " + q(filepath.Join(tr.root, "deploy", "mainnet-miner", "install.sh")) + " --network mainnet --model testmodel:1b --judge off --dir " + q(dir) + " --yes --wallet new"
	cmd := exec.Command(scriptBin, "-qec", line, "/dev/null")
	cmd.Env = []string{"PATH=" + tr.bin + ":" + os.Getenv("PATH"), "HOME=" + tr.home, "TMPDIR=" + tr.home, "CALLS=" + tr.calls,
		"FAKE_ADDRESS=" + installerWallet(t), "TMPDIR=" + tmp}
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install.sh --wallet new on a terminal: %v:\n%s", err, b)
	}
	s, err := Load(filepath.Join(dir, "dendra-guard-test", "dendra-miner.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Owner != "" || s.Wallet != installerWallet(t) {
		t.Fatalf("owner %q, wallet %q, want the new wallet %s", s.Owner, s.Wallet, installerWallet(t))
	}
	for _, want := range []string{"[ok] new wallet " + installerWallet(t), "docker exec dendra-miner-mainnet-miner-1 dendra-miner sweep", "docker exec -it dendra-miner-mainnet-miner-1 dendra-miner wallet recover"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("the output does not say %q:\n%s", want, b)
		}
	}
	if strings.Contains(string(b), "dendra-miner wallet sign") {
		t.Fatalf("the output asks the wallet to sign, which it does not in this mode:\n%s", b)
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "dendra-wallet.*")); len(left) != 0 {
		t.Fatalf("the temporary directory is left: %v", left)
	}
	calls, _ := os.ReadFile(tr.calls)
	if !strings.Contains(string(calls), "[-it] [--log-driver] [none]") {
		t.Fatalf("the wallet was not made by wallet_create:\n%s", calls)
	}
}

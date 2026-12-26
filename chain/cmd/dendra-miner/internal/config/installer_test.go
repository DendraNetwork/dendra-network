package config

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/testaddr"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

// These tests run the shipped installer (deploy/mainnet-miner/install.sh) on a fabricated tree and read what it
// writes, and what it accepts, with the readers the miner itself applies: the installer writes what the miner
// accepts, and refuses what the miner would refuse. Without bash they skip and say so.

var (
	installerValidOwner = "dendra1pyysjzgfpyysjzgfpyysjzgfpyysjzgf8u0rc0" // the 20 bytes 0x09, an address whose checksum holds
	installerDigest     = strings.Repeat("a", 64)
)

// installerRoot finds the repository root from the package directory.
func installerRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "deploy", "mainnet-miner", "install.sh")); err == nil {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			t.Fatal("deploy/mainnet-miner/install.sh not found above the package directory")
		}
		dir = up
	}
}

func installerNeedBash(t *testing.T) string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not available: the installer guard is not measured here")
	}
	return bash
}

type installerTree struct {
	root, networks, bin, home, calls, meminfo string
}

// newInstallerTree copies the shipped installer, hardware policy and compose files into a fresh tree, with a declaration for
// network "mainnet" and a made-up image digest, and fakes for docker, sudo, chown and id in front of the PATH.
func newInstallerTree(t *testing.T, declaration string) *installerTree {
	t.Helper()
	repo := installerRoot(t)
	tr := &installerTree{root: t.TempDir()}
	tr.networks = filepath.Join(tr.root, "deploy", "networks")
	for _, d := range []string{filepath.Join(tr.root, "deploy", "mainnet-miner"), tr.networks, filepath.Join(tr.root, "docker")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// docker-compose.node.yml as well: a declaration with a genesis and bootstrap peers turns the node on, and the installer
	// then requires the node's compose file beside its own.
	for _, f := range []string{"install.sh", "hardware-policy.sh", "card-slots.sh", "keep-running.sh", "update-schedule.sh", "docker-compose.cpu.yml", "docker-compose.card.yml", "docker-compose.yml", "docker-compose.gpu.yml", "docker-compose.node.yml"} {
		data, err := os.ReadFile(filepath.Join(repo, "deploy", "mainnet-miner", f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tr.root, "deploy", "mainnet-miner", f), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, text string) {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The same declaration under both names, each signed as the release key signs a filled declaration (G102):
	// what the cases compare is the form. The --yes cases run on the testnet with --image, which skips the release
	// verification of G33 (dendra/onchain-staging/dendra_mainnet_installer_test.sh plays that one).
	for _, n := range []string{"mainnet", "testnet"} {
		write(filepath.Join(tr.networks, n+".conf"), declaration)
		netsigtest.Sign(t, tr.networks, n)
	}
	tr.bin = filepath.Join(t.TempDir(), "bin")
	tr.home = t.TempDir()
	tr.calls = filepath.Join(t.TempDir(), "calls.log")
	if err := os.MkdirAll(tr.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// The machine of these cases has one card, whatever machine runs the test: nvidia-smi lists it, and the fake docker
	// hands it over (exit 0). Without a card, an install that runs no judge serves nothing and is refused; the card
	// itself is played by dendra_mainnet_gpu_test.sh.
	fakes := map[string]string{
		"docker": "#!/bin/sh\nexit 0\n",
		"sudo":   "#!/bin/sh\nexec \"$@\"\n",
		"chown":  "#!/bin/sh\nprintf 'chown %s\\n' \"$*\" >> \"$CALLS\"\nexit 0\n",
		"id":     "#!/bin/sh\n[ \"${1:-}\" = -u ] && { echo 1000; exit 0; }\nexec /usr/bin/id \"$@\"\n",
		"nvidia-smi": `#!/bin/sh
case "$1" in
  -L) echo 'GPU 0: Fixture Card (UUID: GPU-0)' ;;
  --query-gpu=uuid,memory.total) echo 'GPU-0, 12043' ;;
  *) exit 2 ;;
esac
`,
	}
	for name, body := range fakes {
		if err := os.WriteFile(filepath.Join(tr.bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The machine of these cases has 64 GiB of system memory, whatever machine runs the test: install.sh reads
	// MemTotal for the judge's gate and the node (DENDRA_MEMINFO), and a 16 GB release runner refused --judge on
	// (1 December). The gate itself is played by dendra_mainnet_installer_test.sh.
	tr.meminfo = filepath.Join(t.TempDir(), "meminfo")
	if err := os.WriteFile(tr.meminfo, []byte("MemTotal:       67108864 kB\nMemAvailable:   50331648 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return tr
}

func validDeclaration(chain string) string {
	return "chain_id=" + chain + "\nnode=https://node.example.invalid\nrelay=https://relay.example.invalid\n" +
		"capacity_url=https://capacity.example.invalid/c\nconfig_url=https://config.example.invalid/c\n"
}

func TestInstallerPlanDescribesInformationalReports(t *testing.T) {
	tr := newInstallerTree(t, validDeclaration("dendra-9")+"hw_report_url=https://hw.example.invalid/hw-report\n")
	rc, stdout, stderr := runEnv(t, tr, nil, "--network", "mainnet", "--judge", "off", "--wallet", installerValidOwner)
	if rc != 0 {
		t.Fatalf("installer plan exit %d: %s", rc, stderr)
	}
	for _, line := range []string{
		"Capacity and hardware reports are informational and do not affect mainnet pay.",
		"The miner submits reports when the network registries are available.",
	} {
		if !strings.Contains(stdout, line) {
			t.Errorf("installer plan is missing %q", line)
		}
	}
}

// run starts install.sh with the arguments and returns its exit code and error output.
func (tr *installerTree) run(t *testing.T, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(tr.root, "deploy", "mainnet-miner", "install.sh")}, args...)...)
	cmd.Env = []string{"PATH=" + tr.bin + ":" + os.Getenv("PATH"), "HOME=" + tr.home, "TMPDIR=" + tr.home, "CALLS=" + tr.calls, "DENDRA_NVIDIA_DIRS=", "DENDRA_MEMINFO=" + tr.meminfo}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, stderr.String()
	case errors.As(err, &exit):
		return exit.ExitCode(), stderr.String()
	default:
		t.Fatalf("install.sh did not start: %v", err)
		return -1, ""
	}
}

func TestInstallerWritesWhatTheMinerAccepts(t *testing.T) {
	installerNeedBash(t)
	tr := newInstallerTree(t, validDeclaration("dendra-guard-test"))
	dir := filepath.Join(t.TempDir(), "inst")
	image := "registry.example.invalid/dendra/miner-go@sha256:" + installerDigest
	rc, stderr := tr.run(t, "--network", "testnet", "--image", image, "--model", "testmodel:1b", "--judge", "on", "--owner", installerValidOwner,
		"--stake-max", "123", "--node", "https://own.example.invalid", "--dir", dir, "--yes")
	if rc != 0 {
		t.Fatalf("install.sh exit %d: %s", rc, stderr)
	}
	conf := filepath.Join(dir, "dendra-guard-test", "dendra-miner.conf")
	s, err := Load(conf)
	if err != nil {
		t.Fatalf("the miner refuses the settings file the installer wrote: %v", err)
	}
	if s.Network != "testnet" || s.Judge != "on" || len(s.Models) != 1 || s.Models[0] != "testmodel:1b" ||
		s.Wallet != installerValidOwner || s.Owner != "" || s.StakeMax != 123 || s.Node != "https://own.example.invalid" {
		t.Fatalf("settings read back differ from the options given: %+v", s)
	}
	n, err := LoadNetwork(tr.networks, s.Network)
	if err != nil {
		t.Fatalf("the miner refuses the declaration the installer read: %v", err)
	}
	if n.ChainID != "dendra-guard-test" {
		t.Fatalf("the declaration read back names chain id %q", n.ChainID)
	}

	// The same with judge off and nothing optional but the wallet (R257): the lines that are not given are the miner's
	// defaults, the wallet is paid, and no owner line is written (this machine's key registers the miner, R273).
	dir2 := filepath.Join(t.TempDir(), "inst2")
	if rc, stderr := tr.run(t, "--network", "testnet", "--image", image, "--model", "testmodel:1b", "--judge", "off", "--dir", dir2, "--yes", "--wallet", installerWallet(t)); rc != 0 {
		t.Fatalf("install.sh exit %d: %s", rc, stderr)
	}
	s2, err := Load(filepath.Join(dir2, "dendra-guard-test", "dendra-miner.conf"))
	if err != nil {
		t.Fatalf("the miner refuses the minimal settings file: %v", err)
	}
	if s2.Judge != "off" || s2.Owner != "" || s2.Wallet != installerWallet(t) || s2.Node != "" || s2.StakeMax != installerDefaultStake(t) {
		t.Fatalf("minimal settings read back: %+v", s2)
	}
	if got := s2.Effective(); len(got) == 0 {
		t.Fatal("no effective settings")
	}
	for _, k := range s2.Effective() {
		if (k.Key == "network" || k.Key == "judge" || k.Key == "models") && k.Source != "file" {
			t.Fatalf("%s is not written explicitly by the installer (source %s)", k.Key, k.Source)
		}
	}
}

// installerDefaultStake is the default stake cap, read from Defaults so that the test follows it.
func installerDefaultStake(t *testing.T) uint64 {
	t.Helper()
	var n uint64
	if Defaults["stake_max"] == "auto" {
		return 0
	}
	if _, err := fmt.Sscanf(Defaults["stake_max"], "%d", &n); err != nil {
		t.Fatalf("Defaults[stake_max] is not a number: %v", err)
	}
	return n
}

// The shipped declarations are read as shipped, by the miner's reader and by the installer. The testnet's is refused by
// both, naming relay. The mainnet's is judged in the state the tree ships it (shippedMainnetFault): undeclared, declared
// without its signature, or declared and signed; each state has its own strict answer, and none is skipped.
func TestInstallerShippedDeclarationsAreRefusedByBoth(t *testing.T) {
	installerNeedBash(t)
	repo := installerRoot(t)
	decl, err := os.ReadFile(filepath.Join(repo, "deploy", "networks", "testnet.conf"))
	if err != nil {
		t.Fatal(err)
	}
	_, lerr := LoadNetwork(filepath.Join(repo, "deploy", "networks"), "testnet")
	var e *Error
	if !errors.As(lerr, &e) || e.Key == "" {
		t.Fatalf("testnet: the miner accepts the shipped declaration or does not name a key: %v", lerr)
	}
	tr := newInstallerTree(t, string(decl))
	if err := os.WriteFile(filepath.Join(tr.networks, "testnet.conf"), decl, 0o644); err != nil {
		t.Fatal(err)
	}
	rc, stderr := tr.run(t, "--network", "testnet", "--model", "testmodel:1b", "--judge", "off", "--owner", installerValidOwner, "--dir", filepath.Join(t.TempDir(), "x"))
	if rc != 2 || !strings.Contains(stderr, "relay is empty") {
		t.Fatalf("testnet: installer exit %d, stderr %q, want a refusal naming relay", rc, stderr)
	}
	state, err := shippedMainnetFault(t, repo)
	if err != nil {
		t.Fatalf("deploy/networks/mainnet.conf as shipped (%s): %v", state, err)
	}
	t.Logf("deploy/networks/mainnet.conf as shipped: %s", state)
}

// shippedMainnetFault reads deploy/networks/mainnet.conf of the tree at root, names its state and answers why that state's
// rule does not hold, or nil. The state is read from the files, never assumed:
//   - "undeclared": chain_id is empty. The miner's reader refuses it naming chain_id, and so does the installer, and no
//     mainnet.conf.sig sits beside it;
//   - "declared, unsigned": chain_id is filled and mainnet.conf.sig is absent. The miner refuses it for its signature;
//   - "declared and signed": both are there. The miner's reader accepts it, laid out as the Go miner image lays it out
//     (the networks directory beside RELEASE_SIGNERS, docker/Dockerfile.miner-go) with the tree's docker/RELEASE_SIGNERS,
//     and answers its chain id; the installer's plan accepts the same file.
//
// extra is appended to the installer's arguments: the fabricated trees pass one the installer refuses, so that the check
// of its plan is seen refusing at least once.
func shippedMainnetFault(t *testing.T, root string, extra ...string) (string, error) {
	t.Helper()
	dir := filepath.Join(root, "deploy", "networks")
	decl, err := os.ReadFile(filepath.Join(dir, "mainnet.conf"))
	if err != nil {
		return "unread", err
	}
	chain := ""
	for _, l := range strings.Split(strings.ReplaceAll(string(decl), "\r", ""), "\n") {
		if v, ok := strings.CutPrefix(l, "chain_id="); ok {
			chain = v
		}
	}
	sig, sigErr := os.ReadFile(filepath.Join(dir, "mainnet.conf"+netsig.SigSuffix))
	if sigErr != nil && !errors.Is(sigErr, os.ErrNotExist) {
		return "unread", sigErr
	}
	signed := sigErr == nil
	// The image's layout: <img>/networks/mainnet.conf (and its signature when shipped) beside <img>/RELEASE_SIGNERS.
	img := t.TempDir()
	nets := filepath.Join(img, "networks")
	if err := os.MkdirAll(nets, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nets, "mainnet.conf"), decl, 0o644); err != nil {
		t.Fatal(err)
	}
	if signed {
		if err := os.WriteFile(filepath.Join(nets, "mainnet.conf"+netsig.SigSuffix), sig, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if signers, err := os.ReadFile(filepath.Join(root, "docker", "RELEASE_SIGNERS")); err == nil {
		if err := os.WriteFile(filepath.Join(img, netsig.SignersName), signers, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	n, lerr := LoadNetwork(nets, "mainnet")
	var e *Error
	switch {
	case chain == "":
		if signed {
			return "undeclared", fmt.Errorf("mainnet.conf.sig is shipped beside a file whose chain_id is empty")
		}
		if !errors.As(lerr, &e) || e.Key != "chain_id" {
			return "undeclared", fmt.Errorf("the miner's reader does not refuse it naming chain_id: %v", lerr)
		}
		tr := newInstallerTree(t, string(decl))
		rc, stderr := tr.run(t, "--network", "mainnet", "--model", "testmodel:1b", "--judge", "off", "--owner", installerValidOwner, "--dir", filepath.Join(t.TempDir(), "x"))
		if rc != 2 || !strings.Contains(stderr, "chain_id is empty") {
			return "undeclared", fmt.Errorf("installer exit %d, stderr %q, want a refusal naming chain_id", rc, stderr)
		}
		return "undeclared", nil
	case !signed:
		if !errors.As(lerr, &e) || e.Key != "signature" || !strings.Contains(e.Why, "not signed") {
			return "declared, unsigned", fmt.Errorf("the miner's reader does not refuse it for its absent signature: %v", lerr)
		}
		return "declared, unsigned", nil
	default:
		if lerr != nil {
			return "declared and signed", fmt.Errorf("the miner's reader refuses it as the image lays it out: %v", lerr)
		}
		if n.ChainID != chain {
			return "declared and signed", fmt.Errorf("the miner's reader answers chain id %q, the file says %q", n.ChainID, chain)
		}
		tr := newInstallerTree(t, string(decl))
		args := append([]string{"--network", "mainnet", "--model", "testmodel:1b", "--judge", "off", "--owner", installerValidOwner,
			"--dir", filepath.Join(t.TempDir(), "x")}, extra...)
		rc, stderr := tr.run(t, args...)
		if rc != 0 {
			return "declared and signed", fmt.Errorf("the installer's plan refuses it: exit %d, stderr %q", rc, stderr)
		}
		return "declared and signed", nil
	}
}

// shippedMainnetFault on fabricated trees: each state passes with its own answer, and each broken state is named.
func TestShippedMainnetStatesOnFabricatedTrees(t *testing.T) {
	installerNeedBash(t)
	declared := "chain_id=dendra-fabricated\nnode=https://node.example.invalid\nrelay=https://relay.example.invalid\n" +
		"capacity_url=\nconfig_url=https://config.example.invalid/network-info.txt\nmin_gas_price=0.0025udndr\n" +
		"statesync_rpc=https://node.example.invalid\n"
	undeclared := "chain_id=\nnode=\nrelay=\ncapacity_url=\nconfig_url=\nmin_gas_price=0.0025udndr\n"
	_, other, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	// tree <decl> <sign: "", "bench", "other", "stale"> <signers: true writes the bench key's line into docker/RELEASE_SIGNERS>
	tree := func(decl, sign string, signers bool) string {
		root := t.TempDir()
		dir := filepath.Join(root, "deploy", "networks")
		for _, d := range []string{dir, filepath.Join(root, "docker")} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "mainnet.conf"), []byte(decl), 0o644); err != nil {
			t.Fatal(err)
		}
		if signers {
			line, err := netsig.SignerLine("releases@dendranetwork.com", netsigtest.Key().Public().(ed25519.PublicKey))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "docker", "RELEASE_SIGNERS"), []byte(line+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		key, content := netsigtest.Key(), []byte(decl)
		switch sign {
		case "":
			return root
		case "other":
			key = other
		case "stale":
			content = []byte(strings.Replace(decl, "dendra-fabricated", "dendra-before", 1))
		}
		s, err := netsig.Sign(key, "mainnet", content)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "mainnet.conf"+netsig.SigSuffix), s, 0o644); err != nil {
			t.Fatal(err)
		}
		return root
	}
	for _, c := range []struct {
		name, decl, sign string
		signers          bool
		state, fault     string   // fault: a fragment of the expected error, "" for none
		extra            []string // appended to the installer's arguments
	}{
		{"undeclared", undeclared, "", true, "undeclared", "", nil},
		{"declared, unsigned", declared, "", true, "declared, unsigned", "", nil},
		{"declared and signed", declared, "bench", true, "declared and signed", "", nil},
		{"undeclared with a signature beside it", undeclared, "bench", true, "undeclared", "mainnet.conf.sig is shipped", nil},
		{"signed by a key the signers file does not name", declared, "other", true, "declared and signed", "refuses it as the image lays it out", nil},
		{"signed over another content", declared, "stale", true, "declared and signed", "refuses it as the image lays it out", nil},
		{"signed, no docker/RELEASE_SIGNERS in the tree", declared, "bench", false, "declared and signed", "refuses it as the image lays it out", nil},
		// The miner's reader accepts this file; the installer is run with a --judge it refuses, so its plan refuses.
		{"declared and signed, the installer's plan refuses", declared, "bench", true, "declared and signed", "the installer's plan refuses it",
			[]string{"--judge", "maybe"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			state, err := shippedMainnetFault(t, tree(c.decl, c.sign, c.signers), c.extra...)
			if state != c.state {
				t.Fatalf("state %q, want %q", state, c.state)
			}
			if c.fault == "" {
				if err != nil {
					t.Fatalf("want no fault, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.fault) {
				t.Fatalf("want a fault containing %q, got %v", c.fault, err)
			}
		})
	}
}

// For each value, the installer's plan (exit 0) and the miner's reader agree: both accept it, or both refuse it.
func TestInstallerAndMinerAgreeOnTheDeclaration(t *testing.T) {
	installerNeedBash(t)
	base := map[string]string{"chain_id": "dendra-1", "node": "https://node.example.invalid", "relay": "https://relay.example.invalid",
		"capacity_url": "https://capacity.example.invalid", "config_url": "https://config.example.invalid"}
	cases := []struct{ key, value string }{
		{"chain_id", "dendra-1"}, {"chain_id", "ab"}, {"chain_id", "abc"}, {"chain_id", "-dendra"}, {"chain_id", "Dendra-1"},
		{"chain_id", "dendra_1"}, {"chain_id", "a/b-c"}, {"chain_id", strings.Repeat("a", 50)}, {"chain_id", strings.Repeat("a", 51)},
		{"chain_id", "dendra 1"}, {"chain_id", ""},
		{"node", "tcp://h.example.invalid:1"}, {"node", "http://h.example.invalid"}, {"node", "https://h.example.invalid/p"},
		{"node", "ftp://h.example.invalid"}, {"node", "http://u:p@example.com"}, {"node", "tcp://"}, {"node", "h.example.invalid:1"},
		{"node", ""},
		// G76: the transport rule (wire.CheckTransport, install.sh::transport_ok), clear only to a local host.
		{"node", "tcp://127.0.0.1:26657"}, {"node", "tcp://node:26657"}, {"node", "tcp://dendra-node:26657"}, {"node", "http://DENDRA-NODE:1"}, {"node", "http://[::1]:26657"}, {"node", "http://localhost:1"},
		{"node", "tcp://dendra_node-1:1"}, {"node", "tcp://" + testaddr.Host("192.168.1.0/24", 4) + ":26657"}, {"node", "tcp://" + testaddr.Host("10.0.0.0/24", 1) + ":1"}, {"node", "tcp://3232235777:1"},
		{"node", "tcp://127.0.0.01:1"}, {"node", "tcp://127.256.0.1:1"}, {"node", "http://[2001:db8::1]:1"}, {"node", "http://localhost.example.invalid"},
		{"relay", "http://relay:8080"}, {"relay", "http://127.0.0.1:8080/"}, {"relay", "http://r.example.invalid"}, {"relay", "http://" + testaddr.Host("10.0.0.0/24", 2)},
		{"capacity_url", "http://127.0.0.1:9/c"}, {"capacity_url", "http://c.example.invalid"},
		{"hw_report_url", "http://hw:1/x"}, {"hw_report_url", "http://hw.example.invalid"}, {"hw_report_url", "http://" + testaddr.Host("172.16.0.0/24", 9) + "/hw"},
		{"relay", "https://r.example.invalid"}, {"relay", "https://r.example.invalid/"}, {"relay", "ftp://r.example.invalid"},
		{"relay", "r.example.invalid"}, {"relay", "https://u@example.com"}, {"relay", "http://"},
		{"capacity_url", "https://c.example.invalid"}, {"capacity_url", "ftp://c.example.invalid"}, {"capacity_url", ""},
		{"config_url", "http://c.example.invalid/x"}, {"config_url", "c.example.invalid"},
		{"config_url", "https://c.example.invalid/x"}, {"config_url", "HTTPS://c.example.invalid/x"}, {"config_url", ""},
		{"hw_report_url", "https://hw.example.invalid/hw-report"}, {"hw_report_url", "hw.example.invalid"},
		{"hw_report_url", "https://u@example.com"}, {"hw_report_url", ""},
		// frais-gaz-s2: the gas price, with the node's grammar (chaincli.GasPrice), zero refused.
		{"min_gas_price", "0.025udndr"}, {"min_gas_price", "1udndr"}, {"min_gas_price", "0.000000000000000001udndr"},
		{"min_gas_price", "0.0000000000000000001udndr"}, {"min_gas_price", "0udndr"}, {"min_gas_price", "0.000udndr"},
		{"min_gas_price", "0.5UDNDR"}, {"min_gas_price", ".5udndr"}, {"min_gas_price", "5."}, {"min_gas_price", "5"},
		{"min_gas_price", "1e3udndr"}, {"min_gas_price", "0.5 udndr"}, {"min_gas_price", "-1udndr"},
		{"min_gas_price", "0.025udndr,1uatom"}, {"min_gas_price", ""},
	}
	for _, c := range cases {
		decl := map[string]string{}
		for k, v := range base {
			decl[k] = v
		}
		decl[c.key] = c.value
		var text strings.Builder
		for _, k := range []string{"chain_id", "node", "relay", "capacity_url", "config_url", "hw_report_url", "min_gas_price"} {
			text.WriteString(k + "=" + decl[k] + "\n")
		}
		tr := newInstallerTree(t, text.String())
		_, lerr := LoadNetwork(tr.networks, "mainnet")
		// --node is given every time: the settings file's node does not replace the declared one for the miner,
		// so it must not for the installer either.
		rc, stderr := tr.run(t, "--network", "mainnet", "--model", "testmodel:1b", "--judge", "off",
			"--node", "https://own.example.invalid", "--owner", installerValidOwner, "--dir", filepath.Join(t.TempDir(), "x"))
		if (rc == 0) != (lerr == nil) {
			t.Errorf("%s=%q: installer exit %d (%s), miner reader %v", c.key, c.value, rc, strings.TrimSpace(stderr), lerr)
		}
	}
}

// The same for the options the installer writes into the settings file.
func TestInstallerAndMinerAgreeOnTheSettings(t *testing.T) {
	installerNeedBash(t)
	tr := newInstallerTree(t, validDeclaration("dendra-guard-test"))
	cases := []struct{ opt, key, value string }{
		{"--owner", "owner", installerValidOwner}, {"--owner", "owner", "dendra1"}, {"--owner", "owner", "cosmos1" + strings.Repeat("q", 40)},
		{"--owner", "owner", "dendra1bio"}, {"--owner", "owner", "dendra1" + strings.Repeat("q", 10)},
		{"--owner", "owner", "dendra1" + strings.Repeat("q", 38)}, {"--owner", "owner", "dendra1" + strings.Repeat("q", 90)},
		{"--owner", "owner", "dendra1" + strings.Repeat("q", 91)},
		{"--owner", "owner", "dendra1pyysjzgfpyysjzgfpyysjzgfpyysjzgf8u0rcq"}, {"--owner", "owner", "dendra1pg9q5zs2pg9q5zs2pg9q5zs2pg9q5zs2pg9q5zs2pg9q5zs2pg9qu5gtv0"},
		{"--owner", "owner", "dendra17xpfvakm2amg962yls6f84z3kell8c5l27cvat"},
		{"--stake-max", "stake_max", "0"}, {"--stake-max", "stake_max", "1"}, {"--stake-max", "stake_max", "18446744073709551615"},
		{"--stake-max", "stake_max", "18446744073709551616"}, {"--stake-max", "stake_max", "99999999999999999999"},
		{"--stake-max", "stake_max", "01"}, {"--stake-max", "stake_max", "1e3"}, {"--stake-max", "stake_max", "-1"},
		{"--node", "node", "tcp://h.example.invalid:1"}, {"--node", "node", "ftp://h.example.invalid"},
		{"--node", "node", "http://u:p@example.com"}, {"--node", "node", "h.example.invalid"},
		{"--node", "node", "https://h.example.invalid"}, {"--node", "node", "tcp://127.0.0.1:26657"}, {"--node", "node", "http://node_1:1"}, {"--node", "node", "tcp://dendra-node:26657"},
		{"--node", "node", "tcp://" + testaddr.Host("10.0.0.0/24", 1) + ":1"}, {"--node", "node", "http://h.example.invalid"},
		{"--model", "models", "qwen3:30b-a3b"}, {"--model", "models", "a"}, {"--model", "models", "-x"}, {"--model", "models", "a b"},
		{"--model", "models", strings.Repeat("a", 128)}, {"--model", "models", strings.Repeat("a", 129)},
		{"--model", "models", "org/model:1.5b"},
	}
	for _, c := range cases {
		_, perr := Parse("probe.conf", []byte(c.key+"="+c.value+"\n"))
		args := []string{"--network", "mainnet", "--model", "testmodel:1b", "--judge", "off", "--owner", installerValidOwner, "--dir", filepath.Join(t.TempDir(), "x")}
		if c.opt == "--model" {
			args = []string{"--network", "mainnet", "--judge", "off", "--owner", installerValidOwner, "--dir", filepath.Join(t.TempDir(), "x")}
		}
		if c.opt == "--owner" {
			// The case's owner is the one given (R257 needs one, and only one), in the owner mode, where --owner is
			// the owner= line; without --owner-signs it is the wallet (TestInstallerWritesTheWallet).
			args = []string{"--network", "mainnet", "--model", "testmodel:1b", "--judge", "off", "--owner-signs", "--dir", filepath.Join(t.TempDir(), "x")}
		}
		args = append(args, c.opt, c.value)
		rc, stderr := tr.run(t, args...)
		if (rc == 0) != (perr == nil) {
			t.Errorf("%s %q: installer exit %d (%s), miner reader %v", c.opt, c.value, rc, strings.TrimSpace(stderr), perr)
		}
	}
	// The settings file takes a list of models; the installer serves one (the compose file pulls one model id),
	// so a list parses and is refused by the installer.
	if _, err := Parse("probe.conf", []byte("models=a,b\n")); err != nil {
		t.Fatalf("a model list no longer parses: %v", err)
	}
	if rc, _ := tr.run(t, "--network", "mainnet", "--model", "a,b", "--judge", "off", "--owner", installerValidOwner, "--dir", filepath.Join(t.TempDir(), "x")); rc != 2 {
		t.Fatalf("installer accepted a model list (exit %d)", rc)
	}
	// models=auto parses, and run refuses it (run_verb.go::runCLI); the installer refuses it up front.
	if _, err := Parse("probe.conf", []byte("models=auto\n")); err != nil {
		t.Fatalf("models=auto no longer parses: %v", err)
	}
	if rc, _ := tr.run(t, "--network", "mainnet", "--model", "auto", "--judge", "off", "--owner", installerValidOwner, "--dir", filepath.Join(t.TempDir(), "x")); rc != 2 {
		t.Fatalf("installer accepted --model auto (exit %d)", rc)
	}
	// judge=auto parses; the installer decides on or off from the machine (dendra_mainnet_installer_test.sh).
	if _, err := Parse("probe.conf", []byte("judge=auto\n")); err != nil {
		t.Fatalf("judge=auto no longer parses: %v", err)
	}
	if rc, stderr := tr.run(t, "--network", "mainnet", "--model", "testmodel:1b", "--judge", "auto", "--owner", installerValidOwner, "--dir", filepath.Join(t.TempDir(), "x")); rc != 0 {
		t.Fatalf("installer refused --judge auto (exit %d): %s", rc, stderr)
	}
	if rc, _ := tr.run(t, "--network", "mainnet", "--model", "testmodel:1b", "--judge", "maybe", "--owner", installerValidOwner, "--dir", filepath.Join(t.TempDir(), "x")); rc != 2 {
		t.Fatalf("installer accepted --judge maybe (exit %d)", rc)
	}
}

func TestReinstallKeepsIdentityAndStakeCap(t *testing.T) {
	tr := newInstallerTree(t, validDeclaration("dendra-fixture"))
	dir := t.TempDir()
	args := []string{"--network", "testnet", "--image", "fixture.invalid/miner@sha256:" + installerDigest,
		"--model", "testmodel:1b", "--judge", "on", "--owner", installerValidOwner, "--dir", dir, "--yes"}
	install := func(extra ...string) {
		t.Helper()
		if rc, stderr := tr.run(t, append(args, extra...)...); rc != 0 {
			t.Fatalf("install: %d %s", rc, stderr)
		}
	}
	install("--stake-max", "123")
	dir = filepath.Join(dir, "dendra-fixture")
	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	pass := read("secrets/keyring-passphrase")
	env := read(".env")
	const id = "DENDRA_MINER_ID=dm1fixture"
	var found bool
	lines := strings.Split(env, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "DENDRA_MINER_ID=") {
			lines[i] = id
			found = true
		}
	}
	if !found {
		t.Fatal("missing miner ID")
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(strings.Join(lines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	install()
	if !strings.Contains(read(".env"), "\n"+id+"\n") || read("secrets/keyring-passphrase") != pass {
		t.Fatal("reinstallation replaced the identity or passphrase")
	}
	settings := func() *Settings {
		t.Helper()
		s, err := Load(filepath.Join(dir, "dendra-miner.conf"))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := settings(); s.StakeAuto || s.StakeMax != 123 {
		t.Fatal("reinstallation lost the initial stake cap of 123 udndr")
	}
	install("--stake-max", "auto")
	if !settings().StakeAuto {
		t.Fatal("explicit auto did not replace the cap")
	}
}

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The benches of image-pin: no request leaves the process, every answer comes from pinTransport.

const (
	pinTag  = "v1.2.3"
	pinBase = "https://releases.example/download"
)

var (
	pinMinerRef    = "ghcr.io/dendranetwork/dendra-miner@sha256:" + strings.Repeat("a1", 32)
	pinNodeRef     = "ghcr.io/dendranetwork/dendra-node@sha256:" + strings.Repeat("b2", 32)
	pinCloudRef    = "ghcr.io/dendranetwork/dendra-miner-cloud@sha256:" + strings.Repeat("c3", 32)
	pinMinerGoRef  = "ghcr.io/dendranetwork/dendra-miner-go@sha256:" + strings.Repeat("d4", 32)
	pinGatewayRef  = "ghcr.io/dendranetwork/dendra-gateway@sha256:" + strings.Repeat("e5", 32)
	pinRelayRef    = "ghcr.io/dendranetwork/dendra-relay@sha256:" + strings.Repeat("f6", 32)
	pinGateRef     = "ghcr.io/dendranetwork/dendra-rpc-gate@sha256:" + strings.Repeat("a7", 32)
	pinAccountsRef = "ghcr.io/dendranetwork/dendra-accounts@sha256:" + strings.Repeat("b8", 32)
)

// pinRev is a ref refs/tags/<name> of the kit's clone: an annotated tag object (raw), or a blob when blob is set.
type pinRev struct {
	name string
	raw  []byte
	blob bool
}

func pinBuiltFor(release string) string {
	return "# built-for: kit_version=7 consensus_epoch=16 release=" + release + "\n"
}

// pinRelease is a release as a server holds it, before SHA256SUMS is written and signed.
type pinRelease struct {
	t        *testing.T
	dir      string
	base     string
	key      testKey
	ns       string            // the namespace SHA256SUMS is signed under
	signers  string            // the signers file the kit holds
	files    map[string]string // the attached files, SHA256SUMS and its signature apart
	listed   []string          // the names SHA256SUMS lists; nil: every file, sorted
	sumsEdit func(string) string
	// post edits what the server serves, by full URL, once SHA256SUMS is signed.
	post func(served map[string][]byte)
	// routes answer a full URL in place of what is served.
	routes   map[string]func(*http.Request) (*http.Response, error)
	requests int
	// revs are the refs written into the kit's clone (a git repository at <dir>/kit); noGit leaves the kit a
	// plain directory, kitInside makes it a directory inside a clone.
	revs      []pinRev
	noGit     bool
	kitInside bool
}

func newPinRelease(t *testing.T) *pinRelease {
	t.Helper()
	dir := t.TempDir()
	k := newTestKey(t, dir, "release")
	return &pinRelease{
		t: t, dir: dir, base: pinBase, key: k, ns: nsRelease,
		signers: "# the kit's signers\n" + signersLine("releases@dendranetwork.com", "git,dendra-release", k) + "\n",
		files: map[string]string{
			"dendrad_v1.2.3_linux_amd64.tar.gz": "an archive",
			"miner-image.txt":                   pinBuiltFor(pinTag) + "DENDRA_MINER_IMAGE=" + pinMinerRef + "\n",
			"node-image.txt":                    pinBuiltFor(pinTag) + "DENDRA_NODE_IMAGE=" + pinNodeRef + "\n",
			"cloud-image.txt":                   pinBuiltFor(pinTag) + "DENDRA_MINER_CLOUD_IMAGE=" + pinCloudRef + "\n",
			"miner-go-image.txt":                pinBuiltFor(pinTag) + "DENDRA_MINER_GO_IMAGE=" + pinMinerGoRef + "\n",
			"gateway-image.txt":                 pinBuiltFor(pinTag) + "DENDRA_GATEWAY_IMAGE=" + pinGatewayRef + "\n",
			"relay-image.txt":                   pinBuiltFor(pinTag) + "DENDRA_RELAY_IMAGE=" + pinRelayRef + "\n",
			"gate-image.txt":                    pinBuiltFor(pinTag) + "DENDRA_GATE_IMAGE=" + pinGateRef + "\n",
			"accounts-image.txt":                pinBuiltFor(pinTag) + "DENDRA_ACCOUNTS_IMAGE=" + pinAccountsRef + "\n",
		},
		routes: map[string]func(*http.Request) (*http.Response, error){},
	}
}

func (r *pinRelease) url(name string) string { return r.base + "/" + pinTag + "/" + name }

func pinResponse(req *http.Request, code int, body []byte, length int64) *http.Response {
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: length, Request: req}
}

type pinTransport func(*http.Request) (*http.Response, error)

func (f pinTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// transport signs SHA256SUMS and serves the release.
func (r *pinRelease) transport() http.RoundTripper {
	t := r.t
	t.Helper()
	names := r.listed
	if names == nil {
		for n := range r.files {
			names = append(names, n)
		}
		sort.Strings(names)
	}
	var sums strings.Builder
	for _, n := range names {
		sums.WriteString(sha256Hex([]byte(r.files[n])) + "  " + n + "\n")
	}
	text := sums.String()
	if r.sumsEdit != nil {
		text = r.sumsEdit(text)
	}
	blob, err := signSSHSig(r.key.Priv, r.ns, []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	served := map[string][]byte{r.url(imagePinSums): []byte(text), r.url(imagePinSumsSig): armorSSHSig(blob)}
	for n, b := range r.files {
		served[r.url(n)] = []byte(b)
	}
	if r.post != nil {
		r.post(served)
	}
	return pinTransport(func(req *http.Request) (*http.Response, error) {
		r.requests++
		u := req.URL.String()
		if h, ok := r.routes[u]; ok {
			return h(req)
		}
		if b, ok := served[u]; ok {
			return pinResponse(req, http.StatusOK, b, int64(len(b))), nil
		}
		return pinResponse(req, http.StatusNotFound, []byte("Not Found"), 9), nil
	})
}

type pinCase struct {
	name    string
	prep    func(r *pinRelease)
	args    []string // "@signers" is the signers file written from r.signers, "@kit" a kit holding it
	code    int
	why     string // a part of the one line on stderr
	out     string // stdout, for a verified pin
	noFetch bool   // no request may be made
}

// pinArgs is a full command line. --min-epoch is the epoch of the fixture (pinBuiltFor) unless the case
// names its own: the verb has no default floor.
func pinArgs(extra ...string) []string {
	base := []string{"--tag", pinTag, "--signers", "@signers", "--kit", "@kit", "--base", pinBase}
	for _, e := range extra {
		if e == "--min-epoch" {
			return append(base, extra...)
		}
	}
	return append(append(base, "--min-epoch", "16"), extra...)
}

func runPinCase(t *testing.T, c pinCase) (string, *pinRelease) {
	t.Helper()
	r := newPinRelease(t)
	if c.prep != nil {
		c.prep(r)
	}
	sf := filepath.Join(r.dir, "signers")
	kit := filepath.Join(r.dir, "kit")
	if r.kitInside {
		kit = filepath.Join(r.dir, "kit", "deploy")
	}
	if err := os.MkdirAll(filepath.Join(kit, "docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !r.noGit {
		needTools(t, "git")
		repo := filepath.Join(r.dir, "kit")
		mustRun(t, repo, "git", "init", "-q")
		for _, rv := range r.revs {
			typ := "tag"
			if rv.blob {
				typ = "blob"
			}
			out, err := run(t, repo, rv.raw, "git", "hash-object", "-t", typ, "-w", "--stdin")
			if err != nil {
				t.Fatalf("git hash-object: %v\n%s", err, out)
			}
			mustRun(t, repo, "git", "update-ref", "refs/tags/"+rv.name, strings.TrimSpace(string(out)))
		}
	}
	for _, p := range []string{sf, filepath.Join(kit, "docker", "RELEASE_SIGNERS")} {
		if err := os.WriteFile(p, []byte(r.signers), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var args []string
	for _, a := range c.args {
		switch a {
		case "@signers":
			a = sf
		case "@kit":
			a = kit
		case "@missing":
			a = filepath.Join(r.dir, "no-such-file")
		}
		args = append(args, a)
	}
	var out, errb bytes.Buffer
	code := imagePinVerb(args, &out, &errb, r.transport())
	stderr := errb.String()
	if code != c.code {
		t.Fatalf("exit %d, want %d; stderr: %s", code, c.code, stderr)
	}
	if c.code == codeOK {
		if stderr != "" {
			t.Errorf("a verified pin wrote on stderr: %s", stderr)
		}
		if c.out != "" && out.String() != c.out {
			t.Errorf("stdout %q, want %q", out.String(), c.out)
		}
	} else {
		if out.Len() != 0 {
			t.Errorf("a refusal wrote on stdout: %q", out.String())
		}
		if strings.Count(stderr, "\n") != 1 || !strings.HasSuffix(stderr, "\n") {
			t.Errorf("a refusal is one line, got %q", stderr)
		}
		word := "[updater] image-pin refused: "
		if c.code == codeUnmeasured {
			word = "[updater] image-pin not measured: "
		}
		if !strings.HasPrefix(stderr, word) {
			t.Errorf("stderr %q does not start with %q", stderr, word)
		}
		if !strings.Contains(stderr, c.why) {
			t.Errorf("stderr %q does not say %q", stderr, c.why)
		}
	}
	if c.noFetch && r.requests != 0 {
		t.Errorf("%d request(s) made where none may be", r.requests)
	}
	return out.String(), r
}

// TestImagePin: one verified pin per image file and per way of naming the signers, then one case per
// refusal, each held to the reason it gives, so that a case refused by another guard fails.
func TestImagePin(t *testing.T) {
	cases := append(pinRoleCases(), pinSignatureCases()...)
	cases = append(cases, pinFileCases()...)
	cases = append(cases, pinRequestCases()...)
	seen := map[string]bool{}
	for _, c := range cases {
		if seen[c.name] {
			t.Fatalf("case %s is named twice", c.name)
		}
		seen[c.name] = true
		t.Run(c.name, func(t *testing.T) { runPinCase(t, c) })
	}
}

func setPinFile(name, text string) func(*pinRelease) {
	return func(r *pinRelease) { r.files[name] = text }
}

func pinRoleCases() []pinCase {
	value := "DENDRA_MINER_IMAGE=" + pinMinerRef
	bf := strings.TrimSuffix(pinBuiltFor(pinTag), "\n")
	return []pinCase{
		{name: "ok/miner", args: pinArgs("--file", "miner-image.txt"), out: pinMinerRef + "\n"},
		{name: "ok/node", args: pinArgs("--file", "node-image.txt"), out: pinNodeRef + "\n"},
		{name: "ok/cloud", args: pinArgs("--file", "cloud-image.txt"), out: pinCloudRef + "\n"},
		{name: "ok/miner_go", args: pinArgs("--file", "miner-go-image.txt"), out: pinMinerGoRef + "\n"},
		// The images of the mainnet host's gateway and relay (release-suites-s2): the whole path of each file,
		// fetched, listed by SHA256SUMS, signed, its built-for line and its repository read.
		{name: "ok/gateway", args: pinArgs("--file", "gateway-image.txt"), out: pinGatewayRef + "\n"},
		{name: "ok/relay", args: pinArgs("--file", "relay-image.txt"), out: pinRelayRef + "\n"},
		{name: "refused/gateway_file_pins_the_relay", prep: func(r *pinRelease) {
			r.files["gateway-image.txt"] = pinBuiltFor(pinTag) + "DENDRA_GATEWAY_IMAGE=" + pinRelayRef + "\n"
		}, args: pinArgs("--file", "gateway-image.txt"), code: codeRefused, why: `pins an image of "ghcr.io/dendranetwork/dendra-relay"`},
		{name: "refused/relay_file_under_the_gateway_variable", prep: func(r *pinRelease) {
			r.files["relay-image.txt"] = pinBuiltFor(pinTag) + "DENDRA_GATEWAY_IMAGE=" + pinGatewayRef + "\n"
		}, args: pinArgs("--file", "relay-image.txt"), code: codeRefused, why: "names DENDRA_GATEWAY_IMAGE, the variable of gateway-image.txt"},
		// The host's RPC gate and accounts images (release-genese, T1), the same whole path.
		{name: "ok/gate", args: pinArgs("--file", "gate-image.txt"), out: pinGateRef + "\n"},
		{name: "ok/accounts", args: pinArgs("--file", "accounts-image.txt"), out: pinAccountsRef + "\n"},
		{name: "refused/gate_file_pins_the_accounts_image", prep: func(r *pinRelease) {
			r.files["gate-image.txt"] = pinBuiltFor(pinTag) + "DENDRA_GATE_IMAGE=" + pinAccountsRef + "\n"
		}, args: pinArgs("--file", "gate-image.txt"), code: codeRefused, why: `pins an image of "ghcr.io/dendranetwork/dendra-accounts"`},
		{name: "refused/accounts_file_under_the_gate_variable", prep: func(r *pinRelease) {
			r.files["accounts-image.txt"] = pinBuiltFor(pinTag) + "DENDRA_GATE_IMAGE=" + pinGateRef + "\n"
		}, args: pinArgs("--file", "accounts-image.txt"), code: codeRefused, why: "names DENDRA_GATE_IMAGE, the variable of gate-image.txt"},
		{name: "ok/signers_of_the_kit", args: []string{"--tag", pinTag, "--file", "miner-image.txt", "--kit", "@kit", "--base", pinBase, "--min-epoch", "16"}, out: pinMinerRef + "\n"},
		{name: "ok/min_epoch_equal", args: pinArgs("--file", "miner-image.txt", "--min-epoch", "16"), out: pinMinerRef + "\n"},
		{name: "ok/carriage_return_at_line_end", prep: setPinFile("miner-image.txt", bf+"\r\n"+value+"\r\n"),
			args: pinArgs("--file", "miner-image.txt"), out: pinMinerRef + "\n"},
		{name: "ok/key_allowed_every_namespace", prep: func(r *pinRelease) { r.signers = signersLine("p@x", "", r.key) + "\n" },
			args: pinArgs("--file", "miner-image.txt"), out: pinMinerRef + "\n"},
		{name: "ok/https_redirect_followed", prep: func(r *pinRelease) {
			r.routes[r.url(imagePinSums)] = func(req *http.Request) (*http.Response, error) {
				resp := pinResponse(req, http.StatusFound, nil, 0)
				resp.Header.Set("Location", "https://objects.example/sums")
				return resp, nil
			}
			prev := r.post
			r.post = func(s map[string][]byte) {
				if prev != nil {
					prev(s)
				}
				s["https://objects.example/sums"] = s[r.url(imagePinSums)]
			}
		}, args: pinArgs("--file", "miner-image.txt"), out: pinMinerRef + "\n"},
		{name: "ok/default_base", prep: func(r *pinRelease) { r.base = imagePinDefaultBase },
			args: []string{"--tag", pinTag, "--file", "miner-image.txt", "--signers", "@signers", "--kit", "@kit", "--min-epoch", "16"}, out: pinMinerRef + "\n"},
	}
}

func pinSignatureCases() []pinCase {
	return []pinCase{
		// The signature.
		{name: "refused/key_not_in_signers", prep: func(r *pinRelease) {
			other := newTestKey(r.t, r.dir, "other")
			r.signers = signersLine("releases@dendranetwork.com", "git,dendra-release", other) + "\n"
		}, args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "which is not named in"},
		{name: "refused/key_restricted_to_another_namespace", prep: func(r *pinRelease) {
			r.signers = signersLine("releases@dendranetwork.com", "git", r.key) + "\n"
		}, args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "does not allow under the namespace dendra-release"},
		{name: "refused/signed_under_another_namespace", prep: func(r *pinRelease) {
			r.ns = nsGit
			r.signers = signersLine("p@x", "", r.key) + "\n"
		}, args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: `signed under the namespace "git"`},
		{name: "refused/sums_changed_after_signing", prep: func(r *pinRelease) {
			r.post = func(s map[string][]byte) {
				s[r.url(imagePinSums)] = append(s[r.url(imagePinSums)], []byte(strings.Repeat("0", 64)+"  extra.tar.gz\n")...)
			}
		}, args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "the signature of SHA256SUMS does not verify"},
		{name: "refused/signature_not_armored", prep: func(r *pinRelease) {
			r.post = func(s map[string][]byte) { s[r.url(imagePinSumsSig)] = []byte("not a signature\n") }
		}, args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "SHA256SUMS.sig is not an SSH signature"},

		// SHA256SUMS.
		{name: "refused/sum_of_file_wrong", prep: func(r *pinRelease) {
			r.post = func(s map[string][]byte) {
				s[r.url("miner-image.txt")] = []byte(pinBuiltFor(pinTag) + "DENDRA_MINER_IMAGE=ghcr.io/dendranetwork/dendra-miner@sha256:" + strings.Repeat("ee", 32) + "\n")
			}
		}, args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "is not the one SHA256SUMS lists"},
		{name: "refused/file_not_listed", prep: func(r *pinRelease) {
			r.listed = []string{"dendrad_v1.2.3_linux_amd64.tar.gz", "node-image.txt", "cloud-image.txt"}
		}, args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "SHA256SUMS does not list miner-image.txt"},
		{name: "refused/name_listed_twice", prep: func(r *pinRelease) {
			r.sumsEdit = func(s string) string {
				return s + sha256Hex([]byte(r.files["miner-image.txt"])) + "  miner-image.txt\n"
			}
		}, args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "SHA256SUMS lists miner-image.txt twice"},
		{name: "refused/sums_line_one_space", prep: func(r *pinRelease) {
			r.sumsEdit = func(s string) string { return strings.Replace(s, "  ", " ", 1) }
		}, args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "line 1 of SHA256SUMS is not"},
		{name: "refused/sums_carriage_return", prep: func(r *pinRelease) {
			r.sumsEdit = func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }
		}, args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "SHA256SUMS carries a carriage return"},
		{name: "refused/sums_uppercase_hex", prep: func(r *pinRelease) {
			r.sumsEdit = strings.ToUpper
		}, args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "line 1 of SHA256SUMS is not"},
	}
}

func pinFileCases() []pinCase {
	minerFile := func(lines ...string) func(*pinRelease) {
		return setPinFile("miner-image.txt", strings.Join(lines, "\n")+"\n")
	}
	value := "DENDRA_MINER_IMAGE=" + pinMinerRef
	bf := strings.TrimSuffix(pinBuiltFor(pinTag), "\n")
	return []pinCase{
		{name: "refused/release_of_another_tag", prep: minerFile(strings.Replace(bf, pinTag, "v1.2.4", 1), value),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "was built for release v1.2.4, not for v1.2.3"},
		{name: "refused/epoch_under_min_epoch", args: pinArgs("--file", "miner-image.txt", "--min-epoch", "17"),
			code: codeRefused, why: "built for consensus epoch 16, under the epoch 17"},
		{name: "refused/repository_outside_namespace", prep: minerFile(bf, "DENDRA_MINER_IMAGE=ghcr.io/someone/dendra-miner@sha256:"+strings.Repeat("a1", 32)),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: `pins an image of "ghcr.io/someone/dendra-miner"`},
		{name: "refused/repository_of_another_file", prep: minerFile(bf, "DENDRA_MINER_IMAGE="+pinCloudRef),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: `pins an image of "ghcr.io/dendranetwork/dendra-miner-cloud"`},
		{name: "refused/tag_instead_of_digest", prep: minerFile(bf, "DENDRA_MINER_IMAGE=ghcr.io/dendranetwork/dendra-miner:v1.2.3"),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "by no digest"},
		{name: "refused/digest_uppercase", prep: minerFile(bf, "DENDRA_MINER_IMAGE=ghcr.io/dendranetwork/dendra-miner@sha256:"+strings.Repeat("A1", 32)),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "not sha256:<64 lowercase hex>"},
		{name: "refused/two_value_lines", prep: minerFile(bf, value, value),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "carries 2 value lines"},
		{name: "refused/other_line", prep: minerFile(bf, value, "DENDRA_SOMETHING=1"),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "carries 2 value lines"},
		{name: "refused/variable_of_another_file", prep: minerFile(bf, "DENDRA_NODE_IMAGE="+pinNodeRef),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "names DENDRA_NODE_IMAGE, the variable of node-image.txt"},
		{name: "refused/no_value_line", prep: minerFile(bf),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "carries 0 value lines"},
		{name: "refused/two_built_for_lines", prep: minerFile(bf, bf, value),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "carries 2 built-for lines"},
		{name: "refused/no_built_for_line", prep: minerFile(value),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "carries 0 built-for lines"},
		{name: "refused/malformed_built_for", prep: minerFile("# built-for: kit_version=7 release="+pinTag, value),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "line 1 of miner-image.txt is not '# built-for:"},
		{name: "refused/carriage_return_inside_line", prep: minerFile(bf, "DENDRA_MINER_IMAGE=\r"+pinMinerRef),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "carries a carriage return inside it"},
	}
}

func pinRequestCases() []pinCase {
	value := "DENDRA_MINER_IMAGE=" + pinMinerRef
	big := pinBuiltFor(pinTag) + value + "\n# " + strings.Repeat("x", imagePinMaxBytes) + "\n"
	return []pinCase{
		// Transport and size.
		{name: "refused/http_base", args: []string{"--tag", pinTag, "--file", "miner-image.txt", "--signers", "@signers", "--base", "http://releases.example/download"},
			code: codeRefused, why: "is not an https URL", noFetch: true},
		{name: "refused/base_with_query", args: []string{"--tag", pinTag, "--file", "miner-image.txt", "--signers", "@signers", "--base", "https://releases.example/download?x=1"},
			code: codeRefused, why: "without credentials, query or fragment", noFetch: true},
		{name: "refused/redirect_to_http", prep: func(r *pinRelease) {
			plain := "http://releases.example/download/" + pinTag + "/" + imagePinSums
			r.routes[r.url(imagePinSums)] = func(req *http.Request) (*http.Response, error) {
				resp := pinResponse(req, http.StatusFound, nil, 0)
				resp.Header.Set("Location", plain)
				return resp, nil
			}
			// Were the redirect followed, the same signed list would be found there.
			r.post = func(s map[string][]byte) { s[plain] = s[r.url(imagePinSums)] }
		}, args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "redirected to a URL that is not https"},
		{name: "refused/file_too_big_declared", prep: setPinFile("miner-image.txt", big),
			args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "more than the 65536 this tool reads"},
		{name: "refused/file_too_big_streamed", prep: func(r *pinRelease) {
			r.files["miner-image.txt"] = big
			r.routes[r.url("miner-image.txt")] = func(req *http.Request) (*http.Response, error) {
				return pinResponse(req, http.StatusOK, []byte(big), -1), nil
			}
		}, args: pinArgs("--file", "miner-image.txt"), code: codeRefused, why: "holds more than the 65536 bytes"},

		// The arguments, read before any request.
		{name: "refused/tag_two_parts", args: []string{"--tag", "v1.2", "--file", "miner-image.txt", "--signers", "@signers", "--base", pinBase},
			code: codeRefused, why: `the tag "v1.2" is not a release tag`, noFetch: true},
		{name: "refused/tag_leading_zero", args: []string{"--tag", "v01.2.3", "--file", "miner-image.txt", "--signers", "@signers", "--base", pinBase},
			code: codeRefused, why: "is not a release tag", noFetch: true},
		{name: "refused/tag_path", args: []string{"--tag", "v1.2.3/../../x", "--file", "miner-image.txt", "--signers", "@signers", "--base", pinBase},
			code: codeRefused, why: "is not a release tag", noFetch: true},
		{name: "refused/tag_trailing_newline", args: []string{"--tag", "v1.2.3\n", "--file", "miner-image.txt", "--signers", "@signers", "--base", pinBase},
			code: codeRefused, why: "is not a release tag", noFetch: true},
		{name: "refused/tag_missing", args: []string{"--file", "miner-image.txt", "--signers", "@signers", "--base", pinBase},
			code: codeRefused, why: "is not a release tag", noFetch: true},
		{name: "refused/unknown_file", args: pinArgs("--file", "../SHA256SUMS"), code: codeRefused, why: "is not an image file of a release", noFetch: true},
		{name: "refused/min_epoch_not_decimal", args: pinArgs("--file", "miner-image.txt", "--min-epoch", "-1"), code: codeRefused, why: "is not a decimal epoch", noFetch: true},
		// A floor of zero is no floor: every epoch is at least zero, so the caller that passes it checks nothing.
		{name: "refused/min_epoch_zero", args: pinArgs("--file", "miner-image.txt", "--min-epoch", "0"), code: codeRefused, why: "--min-epoch 0 is no floor", noFetch: true},
		{name: "refused/flag_twice", args: pinArgs("--file", "miner-image.txt", "--tag", "v9.9.9"), code: codeRefused, why: "--tag is given twice", noFetch: true},
		{name: "refused/unknown_argument", args: pinArgs("--file", "miner-image.txt", "--insecure"), code: codeRefused, why: `unexpected argument "--insecure"`, noFetch: true},
		// The clone is required, --signers given or not: its revocations are read on every call.
		{name: "refused/no_kit", args: []string{"--tag", pinTag, "--file", "miner-image.txt", "--base", pinBase, "--min-epoch", "16"},
			code: codeRefused, why: "no --kit given", noFetch: true},
		{name: "refused/signers_without_kit", args: []string{"--tag", pinTag, "--file", "miner-image.txt", "--signers", "@signers", "--base", pinBase, "--min-epoch", "16"},
			code: codeRefused, why: "no --kit given", noFetch: true},
		{name: "refused/no_min_epoch", args: []string{"--tag", pinTag, "--file", "miner-image.txt", "--signers", "@signers", "--base", pinBase},
			code: codeRefused, why: "no --min-epoch given", noFetch: true},
		{name: "refused/min_epoch_empty", args: []string{"--tag", pinTag, "--file", "miner-image.txt", "--signers", "@signers", "--base", pinBase, "--min-epoch", ""},
			code: codeRefused, why: "--min-epoch needs a value", noFetch: true},

		// Not measured.
		{name: "unmeasured/signers_missing", args: []string{"--tag", pinTag, "--file", "miner-image.txt", "--signers", "@missing", "--kit", "@kit", "--base", pinBase, "--min-epoch", "16"},
			code: codeUnmeasured, why: "cannot be read", noFetch: true},
		{name: "unmeasured/signers_malformed", prep: func(r *pinRelease) { r.signers = "releases@dendranetwork.com ssh-rsa AAAA\n" },
			args: pinArgs("--file", "miner-image.txt"), code: codeUnmeasured, why: "is not one this tool verifies with", noFetch: true},
		{name: "unmeasured/signers_without_key", prep: func(r *pinRelease) { r.signers = "# nobody\n" },
			args: pinArgs("--file", "miner-image.txt"), code: codeUnmeasured, why: "names no key", noFetch: true},
		{name: "unmeasured/network_error", prep: func(r *pinRelease) {
			r.routes[r.url(imagePinSums)] = func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") }
		}, args: pinArgs("--file", "miner-image.txt"), code: codeUnmeasured, why: "could not be fetched"},
		{name: "unmeasured/file_absent", prep: func(r *pinRelease) {
			r.post = func(s map[string][]byte) { delete(s, r.url("miner-image.txt")) }
		}, args: pinArgs("--file", "miner-image.txt"), code: codeUnmeasured, why: "miner-image.txt is not published (HTTP 404)"},
		{name: "unmeasured/signature_absent", prep: func(r *pinRelease) {
			r.post = func(s map[string][]byte) { delete(s, r.url(imagePinSumsSig)) }
		}, args: pinArgs("--file", "miner-image.txt"), code: codeUnmeasured, why: "SHA256SUMS.sig is not published (HTTP 404)"},
		{name: "unmeasured/server_error", prep: func(r *pinRelease) {
			r.routes[r.url(imagePinSums)] = func(req *http.Request) (*http.Response, error) {
				return pinResponse(req, http.StatusBadGateway, []byte("bad gateway"), 11), nil
			}
		}, args: pinArgs("--file", "miner-image.txt"), code: codeUnmeasured, why: "answered HTTP 502"},
	}
}

// TestImagePinJSON: --json answers the tag, the file, the reference, the gates and the signing key.
func TestImagePinJSON(t *testing.T) {
	out, r := runPinCase(t, pinCase{args: pinArgs("--file", "node-image.txt", "--json")})
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not one JSON object: %v: %q", err, out)
	}
	want := map[string]any{"tag": pinTag, "file": "node-image.txt", "reference": pinNodeRef,
		"kit_version": float64(7), "consensus_epoch": float64(16), "signer_fingerprint": r.key.FP}
	if len(got) != len(want) {
		t.Errorf("fields %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
}

// TestImagePinTableMatchesWorkflow: each file of the table pins its own repository under its own
// variable, and no two lines share a name, a variable or a repository.
func TestImagePinTableMatchesWorkflow(t *testing.T) {
	names, vars, repos := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, f := range imagePinFiles {
		if names[f.Name] || vars[f.Var] || repos[f.Repo] {
			t.Errorf("%v repeats a name, a variable or a repository of another line", f)
		}
		names[f.Name], vars[f.Var], repos[f.Repo] = true, true, true
	}
	for name, ref := range map[string]string{"miner-image.txt": pinMinerRef, "node-image.txt": pinNodeRef, "cloud-image.txt": pinCloudRef,
		"miner-go-image.txt": pinMinerGoRef, "gateway-image.txt": pinGatewayRef, "relay-image.txt": pinRelayRef,
		"gate-image.txt": pinGateRef, "accounts-image.txt": pinAccountsRef} {
		f := imagePinFileNamed(name)
		if f == nil || !strings.HasPrefix(ref, imagePinRegistry+f.Repo+"@") {
			t.Errorf("%s: table line %v does not pin %s", name, f, ref)
		}
	}
}

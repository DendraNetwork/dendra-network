package main

// image-pin (G33): the image a kit pulls for a release, read from the files the release itself signs, and
// never from a pin committed to main (the release workflow never writes to main).
//
//	dendra-updater image-pin --tag <vX.Y.Z> --file <miner-image.txt|node-image.txt|cloud-image.txt|miner-go-image.txt|gateway-image.txt|relay-image.txt|
//	    gate-image.txt|accounts-image.txt> --min-epoch <N> --kit <dir> [--signers <file>] [--base <https URL>] [--json]
//
// It fetches <base>/<tag>/SHA256SUMS, <base>/<tag>/SHA256SUMS.sig and <base>/<tag>/<file> over https only,
// each capped at imagePinMaxBytes. The signature must hold under the namespace dendra-release for a key
// the signers file allows under that namespace (sshsig.go::verifySSHSig, signers.go::signerSet.permits).
// The signers file is --signers, else <kit>/docker/RELEASE_SIGNERS: the installed kit, already trusted,
// never a file of the release being read. SHA256SUMS must list <file> once, with the sum of the bytes
// fetched; <file> must carry exactly one built-for line naming this tag and an epoch at least --min-epoch,
// and exactly one value line, the variable and the repository of imagePinFiles by full digest. --min-epoch
// has no default (the consensus epoch the chain answers).
//
// The signed revocations (G33, R115) are read before any request, from the clone --kit names (its root,
// never a directory inside another clone): every tag revoke-<n> it holds, in the order of its number, each
// followed under the threshold of a release (trust.go::revocationTrust), as the automatic update follows
// origin's (search.go::runner.readRevocations). A revoked tag is refused, and so is a SHA256SUMS signed by a
// revoked key. A revocation that does not verify is not followed: whoever can push a tag cannot stop a pin
// with it. The caller fetches the revocation tags into the clone first; this verb makes no git request.
//
// Exit codes: 0 verified, the reference alone on stdout (or one JSON object with --json); 2 refused
// (signature, sum, form, epoch, scheme, size, arguments, revocation); 3 not measured (network, a file not
// published, a signers file or the clone's revocations that cannot be read). Every refusal is one line on
// stderr that says why.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// imagePinFile is one image file a release signs: its name, the variable of its value line, and the
// repository its image lives in under imagePinRegistry.
type imagePinFile struct {
	Name, Var, Repo string
}

// imagePinFiles is the one table of the image files a release signs. miner-go-image.txt is the Go miner's
// image, as the job miner-go-image of .github/workflows/release.yml writes it (repository dendra-miner-go,
// variable DENDRA_MINER_GO_IMAGE, read by deploy/mainnet-miner/install.sh). gateway-image.txt and relay-image.txt are
// the images of the mainnet host's gateway and relay (jobs gateway-image and relay-image), checked here by the host
// operator before dendra_host.sh pins them, as are gate-image.txt and accounts-image.txt, the host's RPC gate and
// accounts service (jobs gate-image and accounts-image; dendra_host.sh image gate, image accounts).
var imagePinFiles = []imagePinFile{
	{"miner-image.txt", "DENDRA_MINER_IMAGE", "dendra-miner"},
	{"node-image.txt", "DENDRA_NODE_IMAGE", "dendra-node"},
	{"cloud-image.txt", "DENDRA_MINER_CLOUD_IMAGE", "dendra-miner-cloud"},
	{"miner-go-image.txt", "DENDRA_MINER_GO_IMAGE", "dendra-miner-go"},
	{"gateway-image.txt", "DENDRA_GATEWAY_IMAGE", "dendra-gateway"},
	{"relay-image.txt", "DENDRA_RELAY_IMAGE", "dendra-relay"},
	{"gate-image.txt", "DENDRA_GATE_IMAGE", "dendra-rpc-gate"},
	{"accounts-image.txt", "DENDRA_ACCOUNTS_IMAGE", "dendra-accounts"},
}

const (
	imagePinDefaultBase = "https://github.com/DendraNetwork/dendra-network/releases/download"
	imagePinRegistry    = "ghcr.io/dendranetwork/"
	imagePinSums        = "SHA256SUMS"
	imagePinSumsSig     = "SHA256SUMS.sig"
	// imagePinMaxBytes caps each file fetched: a SHA256SUMS of a release lists about ten files, its
	// signature and an image file are a few hundred bytes each.
	imagePinMaxBytes = 64 << 10
	// imagePinTimeout bounds one request, its redirects and its body included.
	imagePinTimeout      = 30 * time.Second
	imagePinMaxRedirects = 5
)

var (
	imagePinSumsLineRE = regexp.MustCompile(`^([0-9a-f]{64})  ([A-Za-z0-9._+-]+)$`)
	imagePinBuiltForRE = regexp.MustCompile(`^# built-for: kit_version=([0-9]+) consensus_epoch=([0-9]+) release=(\S+)$`)
	imagePinDigestRE   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	imagePinDecimalRE  = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

	errImagePinInsecure = errors.New("redirected to a URL that is not https")
)

// pinFail is a refusal (codeRefused) or a question left unanswered (codeUnmeasured), with its reason.
type pinFail struct {
	code int
	why  string
}

func pinRefused(format string, a ...any) *pinFail {
	return &pinFail{codeRefused, fmt.Sprintf(format, a...)}
}

func pinUnmeasured(format string, a ...any) *pinFail {
	return &pinFail{codeUnmeasured, fmt.Sprintf(format, a...)}
}

// imagePinResult is what a verified pin answers; --json prints it as is.
type imagePinResult struct {
	Tag               string `json:"tag"`
	File              string `json:"file"`
	Reference         string `json:"reference"`
	KitVersion        uint64 `json:"kit_version"`
	ConsensusEpoch    uint64 `json:"consensus_epoch"`
	SignerFingerprint string `json:"signer_fingerprint"`

	asJSON bool
}

type imagePinArgs struct {
	tag, signers, base, kit string
	file                    imagePinFile
	minEpoch                uint64
	json                    bool
}

// imagePinVerb runs the verb. rt is the transport of every request (nil: http.DefaultTransport); the
// benches pass their own, and the redirect and size rules stay this file's whatever the transport.
func imagePinVerb(args []string, stdout, stderr io.Writer, rt http.RoundTripper) int {
	res, f := imagePin(args, rt)
	if f != nil {
		word := "refused"
		if f.code == codeUnmeasured {
			word = "not measured"
		}
		fmt.Fprintln(stderr, "[updater] image-pin "+word+": "+pinOneLine(f.why))
		return f.code
	}
	if res.asJSON {
		b, err := json.Marshal(res)
		if err != nil {
			fmt.Fprintln(stderr, "[updater] image-pin not measured: "+pinOneLine(err.Error()))
			return codeUnmeasured
		}
		fmt.Fprintln(stdout, string(b))
		return codeOK
	}
	fmt.Fprintln(stdout, res.Reference)
	return codeOK
}

// pinOneLine keeps a reason on one line, whatever text a server or an error put in it.
func pinOneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return ' '
		}
		return r
	}, s)
}

func imagePinFileNamed(name string) *imagePinFile {
	for i := range imagePinFiles {
		if imagePinFiles[i].Name == name {
			return &imagePinFiles[i]
		}
	}
	return nil
}

func imagePinFileOfVar(v string) *imagePinFile {
	for i := range imagePinFiles {
		if imagePinFiles[i].Var == v {
			return &imagePinFiles[i]
		}
	}
	return nil
}

func imagePinFileNames() string {
	var n []string
	for _, f := range imagePinFiles {
		n = append(n, f.Name)
	}
	return strings.Join(n, ", ")
}

// parseImagePinArgs reads the arguments; every one is checked before any request is made.
func parseImagePinArgs(a []string) (*imagePinArgs, *pinFail) {
	vals := map[string]string{}
	out := &imagePinArgs{}
	for i := 0; i < len(a); i++ {
		switch a[i] {
		case "--json":
			if out.json {
				return nil, pinRefused("--json is given twice")
			}
			out.json = true
		case "--tag", "--file", "--kit", "--signers", "--base", "--min-epoch":
			if _, dup := vals[a[i]]; dup {
				return nil, pinRefused("%s is given twice", a[i])
			}
			if i+1 >= len(a) || a[i+1] == "" {
				return nil, pinRefused("%s needs a value", a[i])
			}
			vals[a[i]] = a[i+1]
			i++
		default:
			return nil, pinRefused("unexpected argument %q: image-pin --tag <vX.Y.Z> --file <%s> --min-epoch <N> --kit <dir> [--signers <file>] [--base <https URL>] [--json]", a[i], imagePinFileNames())
		}
	}
	// The tag enters a URL: it is held to the release form before anything else.
	out.tag = vals["--tag"]
	if !releaseTagRE.MatchString(out.tag) {
		return nil, pinRefused("the tag %q is not a release tag vX.Y.Z", out.tag)
	}
	f := imagePinFileNamed(vals["--file"])
	if f == nil {
		return nil, pinRefused("the file %q is not an image file of a release: one of %s", vals["--file"], imagePinFileNames())
	}
	out.file = *f
	minEpoch, haveMin := vals["--min-epoch"]
	if haveMin {
		if !imagePinDecimalRE.MatchString(minEpoch) {
			return nil, pinRefused("--min-epoch %q is not a decimal epoch", minEpoch)
		}
		n, err := strconv.ParseUint(minEpoch, 10, 64)
		if err != nil {
			return nil, pinRefused("--min-epoch %q is out of range", minEpoch)
		}
		if n == 0 {
			return nil, pinRefused("--min-epoch 0 is no floor: pass the consensus epoch the chain answers")
		}
		out.minEpoch = n
	}
	base, f2 := imagePinBase(vals["--base"])
	if f2 != nil {
		return nil, f2
	}
	out.base = base
	// The floor has no default: zero would accept a signed release of any older epoch. The caller passes the
	// consensus epoch the chain answers.
	if !haveMin {
		return nil, pinRefused("no --min-epoch given: pass the consensus epoch the chain answers, an image built for an older epoch is refused against it")
	}
	// The clone is required: its signed revocations are read on every call, never skipped (G33).
	out.kit = vals["--kit"]
	if out.kit == "" {
		return nil, pinRefused("no --kit given: pass the root of the installed kit's clone, whose signed revocations (tags revoke-<n>) are read, and whose docker/RELEASE_SIGNERS is the signers file unless --signers names one")
	}
	out.signers = vals["--signers"]
	if out.signers == "" {
		out.signers = filepath.Join(out.kit, "docker", "RELEASE_SIGNERS")
	}
	return out, nil
}

// imagePinBase is the base URL, https only, with neither credentials, query nor fragment.
func imagePinBase(raw string) (string, *pinFail) {
	if raw == "" {
		raw = imagePinDefaultBase
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", pinRefused("the base %q is not a URL: %v", raw, err)
	}
	if u.Scheme != "https" {
		return "", pinRefused("the base %q is not an https URL: only https is fetched", raw)
	}
	if u.Host == "" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return "", pinRefused("the base %q must be https://host/path, without credentials, query or fragment", raw)
	}
	return strings.TrimRight(raw, "/"), nil
}

// imagePinClient follows https redirects only, and at most imagePinMaxRedirects of them.
func imagePinClient(rt http.RoundTripper) *http.Client {
	return &http.Client{
		Transport: rt,
		Timeout:   imagePinTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" {
				return fmt.Errorf("%w (%s)", errImagePinInsecure, req.URL.Redacted())
			}
			if len(via) >= imagePinMaxRedirects {
				return fmt.Errorf("more than %d redirects", imagePinMaxRedirects)
			}
			return nil
		},
	}
}

// imagePinFetch reads one file of the release: 200 only, at most imagePinMaxBytes.
func imagePinFetch(c *http.Client, u string) ([]byte, *pinFail) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, pinRefused("%s cannot be requested: %v", u, err)
	}
	resp, err := c.Do(req)
	if err != nil {
		if errors.Is(err, errImagePinInsecure) {
			return nil, pinRefused("%v: only https is followed", err)
		}
		return nil, pinUnmeasured("%s could not be fetched: %v", u, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, pinUnmeasured("%s is not published (HTTP 404)", u)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, pinUnmeasured("%s answered HTTP %d", u, resp.StatusCode)
	}
	if resp.ContentLength > imagePinMaxBytes {
		return nil, pinRefused("%s declares %d bytes, more than the %d this tool reads", u, resp.ContentLength, imagePinMaxBytes)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, imagePinMaxBytes+1))
	if err != nil {
		return nil, pinUnmeasured("%s could not be read: %v", u, err)
	}
	if len(b) > imagePinMaxBytes {
		return nil, pinRefused("%s holds more than the %d bytes this tool reads", u, imagePinMaxBytes)
	}
	return b, nil
}

// imagePinVerifySums holds the signature of SHA256SUMS to the signers file, under dendra-release.
func imagePinVerifySums(set *signerSet, signersPath string, sums, armored []byte) (*signerKey, *pinFail) {
	blob, err := dearmorSSHSig(armored)
	if err != nil {
		return nil, pinRefused("%s is not an SSH signature: %v", imagePinSumsSig, err)
	}
	sig, err := parseSSHSig(blob)
	if err != nil {
		return nil, pinRefused("%s: %v", imagePinSumsSig, err)
	}
	k := set.permits(sig.PublicKey, nsRelease)
	if k == nil {
		fp := ssh.FingerprintSHA256(sig.PublicKey)
		if set.hasFingerprint(fp) {
			return nil, pinRefused("%s is signed by the key %s, which %s does not allow under the namespace %s", imagePinSums, fp, signersPath, nsRelease)
		}
		return nil, pinRefused("%s is signed by the key %s, which is not named in %s", imagePinSums, fp, signersPath)
	}
	if err := verifySSHSig(sig, nsRelease, sums); err != nil {
		return nil, pinRefused("the signature of %s does not verify: %v", imagePinSums, err)
	}
	return k, nil
}

// imagePinListedSum is the sum SHA256SUMS lists for name: every line "<64 lowercase hex>  <name>", no
// name twice, no carriage return, a line feed after the last line.
func imagePinListedSum(sums []byte, name string) (string, *pinFail) {
	text := string(sums)
	if text == "" {
		return "", pinRefused("%s is empty", imagePinSums)
	}
	if strings.Contains(text, "\r") {
		return "", pinRefused("%s carries a carriage return", imagePinSums)
	}
	if !strings.HasSuffix(text, "\n") {
		return "", pinRefused("%s does not end with a line feed", imagePinSums)
	}
	listed := map[string]string{}
	for n, l := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		m := imagePinSumsLineRE.FindStringSubmatch(l)
		if m == nil {
			return "", pinRefused("line %d of %s is not '<64 lowercase hex>  <name>'", n+1, imagePinSums)
		}
		if _, dup := listed[m[2]]; dup {
			return "", pinRefused("%s lists %s twice", imagePinSums, m[2])
		}
		listed[m[2]] = m[1]
	}
	sum, ok := listed[name]
	if !ok {
		return "", pinRefused("%s does not list %s", imagePinSums, name)
	}
	return sum, nil
}

// imagePinParse reads an image file: exactly one built-for line and exactly one value line. A carriage
// return is tolerated at the end of a line, as the readers of docker/NODE_IMAGE do, and nowhere else.
func imagePinParse(spec imagePinFile, body []byte, tag string, minEpoch uint64) (*imagePinResult, *pinFail) {
	text := string(body)
	if strings.TrimSpace(text) == "" {
		return nil, pinRefused("%s is empty", spec.Name)
	}
	var builtFor [][]string
	var values []string
	for n, l := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		l = strings.TrimSuffix(l, "\r")
		if strings.Contains(l, "\r") {
			return nil, pinRefused("line %d of %s carries a carriage return inside it", n+1, spec.Name)
		}
		t := strings.TrimLeft(l, " \t\v\f")
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "#") {
			if strings.Contains(t, "built-for") {
				m := imagePinBuiltForRE.FindStringSubmatch(l)
				if m == nil {
					return nil, pinRefused("line %d of %s is not '# built-for: kit_version=<K> consensus_epoch=<E> release=<tag>'", n+1, spec.Name)
				}
				builtFor = append(builtFor, m)
			}
			continue
		}
		values = append(values, l)
	}
	if len(builtFor) != 1 {
		return nil, pinRefused("%s carries %d built-for lines where exactly one is required", spec.Name, len(builtFor))
	}
	if len(values) != 1 {
		return nil, pinRefused("%s carries %d value lines where exactly one is required", spec.Name, len(values))
	}
	m := builtFor[0]
	kit, err1 := strconv.ParseUint(m[1], 10, 64)
	epoch, err2 := strconv.ParseUint(m[2], 10, 64)
	if err1 != nil || err2 != nil {
		return nil, pinRefused("the gates of the built-for line of %s are out of range", spec.Name)
	}
	if m[3] != tag {
		return nil, pinRefused("%s was built for release %s, not for %s", spec.Name, m[3], tag)
	}
	if epoch < minEpoch {
		return nil, pinRefused("%s was built for consensus epoch %d, under the epoch %d the chain answers", spec.Name, epoch, minEpoch)
	}
	name, ref, ok := strings.Cut(values[0], "=")
	if !ok {
		return nil, pinRefused("the value line of %s is not %s=<reference>", spec.Name, spec.Var)
	}
	if name != spec.Var {
		if other := imagePinFileOfVar(name); other != nil {
			return nil, pinRefused("%s names %s, the variable of %s, where %s is required", spec.Name, name, other.Name, spec.Var)
		}
		return nil, pinRefused("%s names the variable %q where %s is required", spec.Name, name, spec.Var)
	}
	repo, digest, ok := strings.Cut(ref, "@")
	if !ok {
		return nil, pinRefused("%s pins %q by no digest: a tag can name another image tomorrow", spec.Name, ref)
	}
	if repo != imagePinRegistry+spec.Repo {
		return nil, pinRefused("%s pins an image of %q, where %s%s is required", spec.Name, repo, imagePinRegistry, spec.Repo)
	}
	if !imagePinDigestRE.MatchString(digest) {
		return nil, pinRefused("%s pins the digest %q, not sha256:<64 lowercase hex>", spec.Name, digest)
	}
	return &imagePinResult{File: spec.Name, Reference: ref, KitVersion: kit, ConsensusEpoch: epoch}, nil
}

// imagePin verifies the pin of one image file of a release; nothing is written.
func imagePin(args []string, rt http.RoundTripper) (*imagePinResult, *pinFail) {
	a, f := parseImagePinArgs(args)
	if f != nil {
		return nil, f
	}
	raw, err := os.ReadFile(a.signers)
	if err != nil {
		return nil, pinUnmeasured("the signers file %s cannot be read: %v", a.signers, err)
	}
	set, err := parseSigners(raw)
	if err != nil {
		return nil, pinUnmeasured("the signers file %s is not one this tool verifies with: %v", a.signers, err)
	}
	return imagePinWithSigners(a, rt, set)
}

func imagePinWithSigners(a *imagePinArgs, rt http.RoundTripper, set *signerSet) (*imagePinResult, *pinFail) {
	if len(set.Keys) == 0 {
		return nil, pinUnmeasured("the signers file %s names no key", a.signers)
	}
	rev, from, f := imagePinRevocations(a.kit, set)
	if f != nil {
		return nil, f
	}
	if rev.Tags[a.tag] {
		return nil, pinRefused("the release %s is revoked by the signed revocation %s of the clone %s: it is not pinned (read it with git cat-file tag %s)", a.tag, from[a.tag], a.kit, from[a.tag])
	}
	c := imagePinClient(rt)
	dir := a.base + "/" + a.tag + "/"
	sums, f := imagePinFetch(c, dir+imagePinSums)
	if f != nil {
		return nil, f
	}
	armored, f := imagePinFetch(c, dir+imagePinSumsSig)
	if f != nil {
		return nil, f
	}
	k, f := imagePinVerifySums(set, a.signers, sums, armored)
	if f != nil {
		return nil, f
	}
	if rev.Keys[k.Fingerprint] {
		return nil, pinRefused("%s is signed by the key %s, which the signed revocation %s of the clone %s retires", imagePinSums, k.Fingerprint, from[k.Fingerprint], a.kit)
	}
	want, f := imagePinListedSum(sums, a.file.Name)
	if f != nil {
		return nil, f
	}
	body, f := imagePinFetch(c, dir+a.file.Name)
	if f != nil {
		return nil, f
	}
	if got := sha256Hex(body); got != want {
		return nil, pinRefused("the sum of %s (%s) is not the one %s lists (%s)", a.file.Name, got, imagePinSums, want)
	}
	res, f := imagePinParse(a.file, body, a.tag, a.minEpoch)
	if f != nil {
		return nil, f
	}
	res.Tag, res.SignerFingerprint, res.asJSON = a.tag, k.Fingerprint, a.json
	return res, nil
}

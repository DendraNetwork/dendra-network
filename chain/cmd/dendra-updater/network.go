package main

// network (G102): the kit's network files, deploy/networks/<name>.conf, each signed by the release key beside it in
// <name>.conf.sig, which the miner reads under /app/networks (dendra-miner/internal/config/config.go::LoadNetwork).
//
//	dendra-updater network payload <name>.conf
//	    the text a signer signs, on stdout:
//	    dendra-updater network payload mainnet.conf | ssh-keygen -Y sign -n dendra-network -f <key> > mainnet.conf.sig
//	dendra-updater network verify (--signers <file> | --kit <dir>) <name>.conf
//	    the signature <name>.conf.sig verified, by this tool's own verifier of release signatures (sshsig.go,
//	    signers.go), under the namespace dendra-network, for a key the signers file allows under it
//
// The text signed is internal/netsig::Payload: the file's bytes framed with its network's name, so that one
// network's signature never vouches for another's file. The signers file is --signers, else
// <kit>/docker/RELEASE_SIGNERS, the installed kit, as image-pin reads it. The miner verifies with
// internal/netsig::Verify; network_test.go holds the two verifiers and ssh-keygen -Y verify to one answer.
//
// Exit codes: 0 verified (one line on stdout naming the principal and the key); 2 refused (no signature, a
// signature that does not hold, a key not allowed, a name that is not a network's, arguments); 3 not measured
// (the file, its signature or the signers file cannot be read).

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig"
	"golang.org/x/crypto/ssh"
)

// nsNetwork is the namespace of a network file's signature: a namespace of its own (sshsig.go, nsGit and the rest).
const nsNetwork = netsig.Namespace

const networkUsage = "usage: dendra-updater network payload <name>.conf | dendra-updater network verify (--signers <file> | --kit <dir>) <name>.conf"

// networkName answers the network a file path names: <dir>/<name>.conf.
func networkName(path string) (string, error) {
	base := filepath.Base(path)
	name, ok := strings.CutSuffix(base, ".conf")
	if !ok || name == "" {
		return "", fmt.Errorf("%s is not a network file (<name>.conf)", base)
	}
	if _, err := netsig.Payload(name, nil); err != nil {
		return "", err
	}
	return name, nil
}

// errOversized is the answer of readCapped for a file over its bound: a refusal, where an unreadable file is
// not measured.
var errOversized = errors.New("over its bound")

func readCapped(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes: %w", path, limit, errOversized)
	}
	return b, nil
}

// networkFileMax bounds a network file, as the miner bounds it (internal/config/config.go::MaxFileBytes).
const networkFileMax = 64 << 10

// verifyNetworkFile holds sig to the signers file raw for the network file name with bytes content, and answers
// the line that allows its key, or a refusal.
func verifyNetworkFile(raw []byte, name string, content, sig []byte) (*signerKey, error) {
	set, err := parseSigners(raw)
	if err != nil {
		return nil, fmt.Errorf("the signers file is not one this tool verifies with: %v", err)
	}
	if len(set.Keys) == 0 {
		return nil, fmt.Errorf("the signers file names no key")
	}
	if len(sig) > netsig.MaxSigBytes {
		return nil, fmt.Errorf("the signature exceeds %d bytes", netsig.MaxSigBytes)
	}
	msg, err := netsig.Payload(name, content)
	if err != nil {
		return nil, err
	}
	blob, err := dearmorSSHSig(sig)
	if err != nil {
		return nil, err
	}
	s, err := parseSSHSig(blob)
	if err != nil {
		return nil, err
	}
	// The signature's namespace is held by verifySSHSig below, which refuses another one by name.
	k := set.permits(s.PublicKey, nsNetwork)
	if k == nil {
		return nil, fmt.Errorf("signed by %s, a key the signers file does not allow under %s", ssh.FingerprintSHA256(s.PublicKey), nsNetwork)
	}
	if err := verifySSHSig(s, nsNetwork, msg); err != nil {
		return nil, err
	}
	return k, nil
}

func networkVerb(args []string, stdout, stderr io.Writer) int {
	refuse := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "[updater] network refused: "+format+"\n", a...)
		return codeRefused
	}
	unmeasured := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "[updater] network not measured: "+format+"\n", a...)
		return codeUnmeasured
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, networkUsage)
		return codeRefused
	}
	switch args[0] {
	case "payload":
		if len(args) != 2 {
			fmt.Fprintln(stderr, networkUsage)
			return codeRefused
		}
		name, err := networkName(args[1])
		if err != nil {
			return refuse("%v", err)
		}
		content, err := readCapped(args[1], networkFileMax)
		if err != nil {
			return unmeasured("%v", err)
		}
		msg, err := netsig.Payload(name, content)
		if err != nil {
			return refuse("%v", err)
		}
		_, _ = stdout.Write(msg)
		return codeOK
	case "verify":
		signers, file := "", ""
		rest := args[1:]
		for len(rest) > 0 {
			switch {
			case len(rest) >= 2 && rest[0] == "--signers" && signers == "":
				signers, rest = rest[1], rest[2:]
			case len(rest) >= 2 && rest[0] == "--kit" && signers == "":
				signers, rest = filepath.Join(rest[1], "docker", "RELEASE_SIGNERS"), rest[2:]
			case len(rest) == 1 && !strings.HasPrefix(rest[0], "-") && file == "":
				file, rest = rest[0], nil
			default:
				fmt.Fprintln(stderr, networkUsage)
				return codeRefused
			}
		}
		if signers == "" || file == "" {
			fmt.Fprintln(stderr, networkUsage)
			return codeRefused
		}
		name, err := networkName(file)
		if err != nil {
			return refuse("%v", err)
		}
		raw, err := readCapped(signers, netsig.MaxSignersBytes)
		if err != nil {
			return unmeasured("the signers file cannot be read: %v", err)
		}
		content, err := readCapped(file, networkFileMax)
		if errors.Is(err, errOversized) {
			return refuse("%v", err)
		}
		if err != nil {
			return unmeasured("%v", err)
		}
		sig, err := readCapped(file+netsig.SigSuffix, netsig.MaxSigBytes)
		if os.IsNotExist(err) {
			return refuse("%s is not signed: %s is absent", filepath.Base(file), filepath.Base(file)+netsig.SigSuffix)
		}
		if errors.Is(err, errOversized) {
			return refuse("%v", err)
		}
		if err != nil {
			return unmeasured("%v", err)
		}
		k, err := verifyNetworkFile(raw, name, content, sig)
		if err != nil {
			return refuse("%s: %v", filepath.Base(file), err)
		}
		fmt.Fprintf(stdout, "verified network=%s principal=%s key=%s\n", name, k.Principal, k.Fingerprint)
		return codeOK
	}
	fmt.Fprintln(stderr, networkUsage)
	return codeRefused
}

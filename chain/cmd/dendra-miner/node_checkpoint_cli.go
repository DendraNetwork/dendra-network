package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

type checkpointReceipt struct {
	Point     string    `json:"point"`
	Signature string    `json:"signature"`
	Expires   time.Time `json:"expires"`
}

func checkpointRead(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return wire.ReadBounded(f, limit)
}

func (h nodeHome) checkPoint(floor uint64, dir string, run checkpointRun) (r checkpointReceipt, err error) {
	n := h.network
	server := n.StateSyncRPC[0]
	genesis, err := h.get(n.GenesisURL, wire.MaxHTTPBody)
	if err != nil {
		return r, err
	}
	if got := wire.Digest(genesis); got != n.GenesisSHA256 || genesisChainID(genesis) != n.ChainID {
		return r, fmt.Errorf("read genesis %s for %q, expected %s for %q", got, genesisChainID(genesis), n.GenesisSHA256, n.ChainID)
	}
	work, err := os.MkdirTemp(h.home, ".check-")
	if err != nil {
		return r, err
	}
	defer os.RemoveAll(work)
	h.home = work
	get := h.get
	url := server + "/snapshots/" + n.Name + "-checkpoint.conf"
	// Pin exactly the bytes passed to the signature verifier. Re-read both
	// after restoration so a rotation cannot leave a green check for a mix.
	h.get = func(u string, limit int64) ([]byte, error) {
		if u != url && u != url+".sig" {
			return get(u, limit)
		}
		var b []byte
		var e error
		if dir != "" {
			b, e = checkpointRead(filepath.Join(dir, filepath.Base(u)), limit)
		} else {
			b, e = get(u, limit)
		}
		if e != nil {
			return nil, e
		}
		hash := &r.Point
		if u != url {
			hash = &r.Signature
		}
		got := wire.Digest(b)
		if *hash != "" && got != *hash {
			return nil, fmt.Errorf("%s changed to %s, expected %s", u, got, *hash)
		}
		*hash = got
		return b, nil
	}
	p, err := h.releasePoint(server, floor)
	if err != nil {
		return r, err
	}
	if dir != "" {
		if err = os.Link(filepath.Join(dir, p.Digest+".tar.gz"), filepath.Join(work, p.Digest+".part")); err != nil {
			return r, err
		}
	} else {
		req, e := http.NewRequest("GET", server+"/snapshots/"+p.Digest+".tar.gz", nil)
		if e != nil {
			return r, e
		}
		req.Header.Set("Range", "bytes=0-0")
		req.Header.Set("Accept-Encoding", "identity")
		response, e := h.snapshot.client.Do(req)
		if e != nil {
			return r, e
		}
		body, e := wire.ReadBounded(response.Body, 1)
		response.Body.Close()
		want := fmt.Sprintf("bytes 0-0/%d", p.Size)
		if e != nil || len(body) != 1 || response.StatusCode != 206 || response.Header.Get("Content-Range") != want {
			return r, fmt.Errorf("read HTTP %d range %q (%v), expected 206 and %s", response.StatusCode, response.Header.Get("Content-Range"), e, want)
		}
		// Verify the range byte as part of the archive and resume through the kit.
		if err = os.WriteFile(filepath.Join(work, p.Digest+".part"), body, 0600); err != nil {
			return r, err
		}
	}
	if _, err = h.stagePoint(server, p, genesis); err != nil {
		return r, err
	}
	if dir != "" {
		if err = h.confirmPoint(p, filepath.Join(dir, p.Digest+".tar.gz")); err != nil {
			return r, err
		}
		d, e := stakingPeriod(server, run)
		if e != nil || p.Life > int64((d-24*time.Hour)/time.Second) {
			return r, fmt.Errorf("read staking period %s (%v), expected at least a day beyond %d s", d, e, p.Life)
		}
	}
	if _, err = h.releasePoint(server, floor); err != nil {
		return r, err
	}
	r.Expires = h.snapshot.expires
	if !time.Now().Before(r.Expires) {
		return r, fmt.Errorf("checkpoint expired at %s during verification", r.Expires)
	}
	return r, nil
}

func init() {
	verbsWithoutNetwork["node-checkpoint"] = true
	verbs["node-checkpoint"] = func(args []string) int {
		if err := checkpointCommand(args, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "Checkpoint refused: %v. Check the local node, image files and disk, then retry with a fresh snapshot.\n", err)
			return exitRefused
		}
		return 0
	}
}

func checkpointCommand(args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("no action, expected prepare, verify or check")
	}
	f := flag.NewFlagSet("node-checkpoint", flag.ContinueOnError)
	name := f.String("network", "", "network name")
	built := f.String("built-for", "", "image metadata directory")
	networks := f.String("networks", "", "directory of signed network declarations")
	port := f.Uint("port", 0, "RPC port on 127.0.0.1")
	home := f.String("source", "", "access node home")
	dir := f.String("bundle", "", "private directory for the checkpoint and archive")
	chain := f.String("chain", "", "expected chain id")
	genesisHash := f.String("genesis-sha256", "", "expected genesis digest")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	action := args[0]
	if f.NArg() != 0 || *name == "" || *built == "" || action != "prepare" && action != "verify" && action != "check" {
		return fmt.Errorf("read %q, expected prepare, verify or check with --network and --built-for", action)
	}
	n := &config.Network{Name: *name, ChainID: *chain, GenesisSHA256: *genesisHash}
	var err error
	if action != "prepare" {
		if *networks == "" {
			return fmt.Errorf("missing --networks, supply signed declarations")
		}
		n, err = config.LoadNetwork(*networks, *name)
		if err != nil {
			return err
		}
		if len(n.StateSyncRPC) != 1 || !trustServer.MatchString(n.StateSyncRPC[0]) {
			return fmt.Errorf("read %v, expected one HTTPS state sync address", n.StateSyncRPC)
		}
	}
	h := nodeHome{network: n, out: out, snapshot: &snapshotSource{client: wire.NetworkClient(90*time.Second, nil), restore: restoreSnapshot}}
	runner, err := chaincli.NewRunner()
	if err != nil {
		return err
	}
	run := func(a ...string) (string, error) {
		stdout, stderr, e := runner.Run("", a...)
		if e != nil {
			return "", fmt.Errorf("dendrad %s: %s", a[0], chaincli.Cause(e, stderr))
		}
		// Cobra's list command may print to stderr.
		if a[0] == "snapshots" && a[1] == "list" && stdout == "" {
			return stderr, nil
		}
		return stdout, nil
	}
	if action == "check" {
		if *dir != "" || *port != 0 || *home != "" {
			return fmt.Errorf("read local options, expected only the signed public address")
		}
		h.get = func(url string, limit int64) ([]byte, error) {
			if url == n.GenesisURL {
				return httpsGet(genesisTimeout)(url, limit)
			}
			return httpsGet(trustTimeout)(url, limit)
		}
	} else {
		if *port == 0 || *port > 65535 || !filepath.IsAbs(*home) || !filepath.IsAbs(*dir) {
			return fmt.Errorf("read port %d, source %q and bundle %q, expected a loopback port and absolute paths", *port, *home, *dir)
		}
		server := fmt.Sprintf("http://127.0.0.1:%d", *port)
		n.StateSyncRPC = []string{server}
		h.home = filepath.Dir(*dir)
		n.GenesisURL = filepath.Join(*home, "config", "genesis.json")
		h.get = func(url string, limit int64) ([]byte, error) {
			if url == n.GenesisURL {
				return checkpointRead(url, limit)
			}
			if !strings.HasPrefix(url, server+"/") {
				return nil, fmt.Errorf("address %q, expected %s", url, server)
			}
			b, code, e := wire.NetworkJSON("GET", url, nil, nil, trustTimeout, limit)
			if e != nil || code != 200 {
				return nil, fmt.Errorf("%s returned %d (%v), expected 200", url, code, e)
			}
			return b, nil
		}
	}
	floor, err := replayFloorAt(n.StateSyncRPC[0], *built)
	if err != nil {
		return err
	}
	if action == "prepare" {
		genesis, e := h.get(n.GenesisURL, wire.MaxHTTPBody)
		if e != nil {
			return e
		}
		if got := wire.Digest(genesis); got != n.GenesisSHA256 || n.ChainID == "" || genesisChainID(genesis) != n.ChainID {
			return fmt.Errorf("read genesis %s for %q, expected %s for %q", got, genesisChainID(genesis), n.GenesisSHA256, n.ChainID)
		}
		return h.produceCheckpoint(filepath.Join(*home, "data", "snapshots"), *dir, genesis, floor, run)
	}
	h.snapshot.signers = config.SignersFile(*networks)
	receipt, err := h.checkPoint(floor, *dir, run)
	if err != nil {
		return err
	}
	if action == "verify" {
		data, _ := json.Marshal(receipt)
		return wire.PrivateWrite(filepath.Join(*dir, "receipt.json"), data)
	}
	return nil
}

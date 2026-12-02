package chaincli

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/client"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/testaddr"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// G76 (audit M2): every `dendrad` call the miner starts is held to the transport rule on its --node, before
// the child starts: an unencrypted node address is dialled only on this machine or the kit's own network.
func TestRunRefusesAClearRemoteNodeBeforeStarting(t *testing.T) {
	dir := t.TempDir()
	mark := filepath.Join(dir, "started")
	bin := filepath.Join(dir, "dendrad")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ntouch "+mark+"\necho '{}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Bin: bin}
	for _, args := range [][]string{
		{"query", "block", "--node", "tcp://203.0.113.7:26657"},
		{"status", "--node=http://rpc.example.invalid:26657"},
		{"tx", "bank", "send", "--node", "http://" + testaddr.Host("192.168.1.0/24", 4) + ":26657", "--output", "json"},
	} {
		if _, _, err := r.Run("", args...); !errors.Is(err, wire.ErrClearRemote) {
			t.Fatalf("%v: %v, want ErrClearRemote", args, err)
		}
		if _, err := os.Stat(mark); err == nil {
			t.Fatalf("%v: dendrad started", args)
		}
	}
	if _, _, err := r.Run("", "status", "--node"); err == nil {
		t.Fatal("a --node without a value was passed to dendrad")
	}
	for _, args := range [][]string{
		{"status"}, {"status", "--node", "https://rpc.example.invalid/rpc"}, {"status", "--node", "tcp://localhost:26657"},
		{"status", "--node=tcp://127.0.0.1:26657"},
	} {
		if out, _, err := r.Run("", args...); err != nil || strings.TrimSpace(out) != "{}" {
			t.Fatalf("%v: %q, %v, want dendrad run", args, out, err)
		}
	}
}

// The hypothesis the audit left unverified (M2): `dendrad --node https://host/path` is served through a path
// behind a proxy, and a certificate the system roots do not know is refused. dendrad builds its node client
// with client.NewClientFromNode; the same function is called here, in a child that trusts the bench's
// certificate through SSL_CERT_FILE (read once per process, hence the child), and in this process, which
// does not trust it.
func TestNodeClientOverTLSIsVerifiedAndKeepsItsPath(t *testing.T) {
	if os.Getenv("KIT_TLS_CHILD") != "" {
		return
	}
	var paths atomic.Value
	paths.Store("")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths.Store(r.URL.Path)
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"response":{"data":"bench","last_block_height":"7"}}}`))
	}))
	defer srv.Close()
	node := srv.URL + "/rpc"

	c, err := client.NewClientFromNode(node)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := c.ABCIInfo(ctx); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("an unknown certificate: %v, want a certificate refusal", err)
	}
	if p := paths.Load().(string); p != "" {
		t.Fatalf("the request reached the server (%s) across an unverified session", p)
	}

	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestNodeClientChild$", "-test.v")
	cmd.Env = append(os.Environ(), "KIT_TLS_CHILD="+node, "SSL_CERT_FILE="+ca, "SSL_CERT_DIR="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "CHILD_OK height=7") {
		t.Fatalf("the trusted node: %v\n%s", err, out)
	}
	if p := paths.Load().(string); p != "/rpc" {
		t.Fatalf("the node was served at %q, want the declared path /rpc", p)
	}
}

func TestNodeClientChild(t *testing.T) {
	node := os.Getenv("KIT_TLS_CHILD")
	if node == "" {
		t.Skip("run by TestNodeClientOverTLSIsVerifiedAndKeepsItsPath")
	}
	c, err := client.NewClientFromNode(node)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := c.ABCIInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("CHILD_OK height=%d", info.Response.LastBlockHeight)
}

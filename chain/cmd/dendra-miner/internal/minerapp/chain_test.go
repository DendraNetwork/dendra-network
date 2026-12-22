//go:build linux

package minerapp

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Run the actual query CLI against an in-process CometBFT endpoint. No chain process or funded account.
func TestDendradReadsFabricatedChain(t *testing.T) {
	cli, err := exec.LookPath("dendrad")
	if err != nil {
		t.Skip("dendrad is not installed")
	}
	s := rig(t)
	t.Setenv("HOME", t.TempDir())
	const address = "dendra1tkdp0jmsh9en4twqwwjycgvgn5enykr5qshcfw"
	bytesField := func(field byte, v string) string {
		return string(append(binary.AppendUvarint([]byte{field<<3 | 2}, uint64(len(v))), []byte(v)...))
	}
	uintField := func(field byte, v uint64) string { return string(binary.AppendUvarint([]byte{field << 3}, v)) }
	help, err := exec.Command(cli, "query", "jobs", "--help").Output()
	if err != nil {
		t.Fatal(err)
	}
	required := "Required stake · " + address + "</dt><dd>Not read</dd>"
	if strings.Contains(string(help), "required-stake ") {
		required = "1.111111 DNDR"
	}
	height := "48"
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any
			Method string
			Params map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch req.Method {
		case "status":
			result = map[string]any{"node_info": map[string]string{"network": "dendra"}, "sync_info": map[string]any{"latest_block_height": height, "catching_up": false, "latest_block_time": time.Now().UTC().Format(time.RFC3339)}}
		case "block_results":
			result = map[string]any{"height": height, "txs_results": nil, "finalize_block_events": nil}
		case "abci_query":
			route := value(req.Params, "path")
			var msg string
			switch {
			case strings.HasSuffix(route, "/GetMiner"):
				msg = bytesField(1, bytesField(1, "dm1card-b")+bytesField(2, address)+uintField(4, 1234567)+bytesField(5, address))
			case strings.HasSuffix(route, "/Balance"):
				msg = bytesField(1, bytesField(1, "udndr")+bytesField(2, "7654321"))
			case strings.HasSuffix(route, "/RequiredStake"):
				msg = uintField(1, 1111111) + uintField(3, 123)
			default:
				t.Errorf("unknown query %s", route)
			}
			if value(req.Params, "height") != height {
				t.Errorf("query height %v", req.Params["height"])
			}
			result = map[string]any{"response": map[string]any{"code": 0, "height": height, "value": base64.StdEncoding.EncodeToString([]byte(msg))}}
		default:
			t.Errorf("unexpected RPC %s", req.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer node.Close()
	dir := filepath.Join(s.install.root, "gpu", "1")
	raw, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		t.Fatal(err)
	}
	put(t, dir, "status", strings.ReplaceAll(string(raw), "https://node.invalid/rpc", node.URL))
	original := s.install.run
	s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) > 2 && args[0] == "exec" && args[2] == "dendrad" {
			cmd := exec.CommandContext(ctx, cli, args[3:]...)
			out, err := cmd.Output()
			if e, ok := err.(*exec.ExitError); ok && (args[3] != "query" || args[5] != "required-stake" || required == "1.111111 DNDR") {
				t.Log(args[3:], string(e.Stderr))
			}
			return out, err
		}
		return original(ctx, args...)
	}
	body := exchange(s, "GET", "/?slot=1&view=earnings", "", "", "", nil).Body.String()
	for _, want := range []string{"1.234567 DNDR", "7.654321 DNDR", required, "No refund recorded"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s: %s", want, body)
		}
	}
}

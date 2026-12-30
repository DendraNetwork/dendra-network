package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

const sequenceHint = "account sequence mismatch, expected 1, got 0: incorrect account sequence"

// Only the pending simulation uses this transport. It has no signer.
func sequenceTransport(t *testing.T, c *chainClient, mode string) {
	t.Helper()
	base := c.http.Transport
	c.http.Transport = signerTransport(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		switch {
		case strings.Contains(r.URL.Path, "/account_info/"):
			out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
			info := map[string]string{"address": signerAddress, "account_number": "9", "sequence": "0"}
			switch mode {
			case "missing number":
				delete(info, "account_number")
			case "moved":
				info["sequence"] = "1"
			case "wrong address":
				info["address"] = "wrong"
			case "wrong height":
				out.Header().Set("x-cosmos-block-height", "42")
			}
			require.NoError(t, json.NewEncoder(out).Encode(map[string]any{"info": info}))
		case r.URL.Path == "/cosmos/tx/v1beta1/simulate":
			require.Equal(t, "POST", r.Method)
			var draft struct {
				Tx struct {
					Body struct {
						Messages []map[string]string
						Until    string `json:"timeout_height"`
					}
					Auth struct {
						Signers []struct{ Sequence string } `json:"signer_infos"`
					} `json:"auth_info"`
				}
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&draft))
			require.Equal(t, "1", draft.Tx.Auth.Signers[0].Sequence)
			require.Equal(t, "43", draft.Tx.Body.Until)
			require.Equal(t, map[string]string{"@type": "/dendra.jobs.v1.MsgOpenJob", "creator": signerAddress, "job_id": deliveryID, "fee": "100", "model_id": "bench-text"}, draft.Tx.Body.Messages[0])
			switch mode {
			case "gone":
				out.WriteHeader(503)
			case "missing gas":
				fmt.Fprint(out, `{"gas_info":{}}`)
			case "zero gas":
				fmt.Fprint(out, `{"gas_info":{"gas_used":"0"}}`)
			case "overflow":
				fmt.Fprint(out, `{"gas_info":{"gas_used":"9223372036854775807"}}`)
			case "contradiction":
				fmt.Fprint(out, `{"code":32,"gas_info":{"gas_used":"1000"}}`)
			default:
				fmt.Fprint(out, `{"gas_info":{"gas_used":"1000"}}`)
			}
		default:
			return base.RoundTrip(r)
		}
		return out.Result(), nil
	})
}

func TestPendingSequenceEvidence(t *testing.T) {
	for _, mode := range []string{"valid", "missing number", "moved", "wrong address", "wrong height", "gone", "missing gas", "zero gas", "overflow", "contradiction", "ambiguous", "overshoot"} {
		t.Run(mode, func(t *testing.T) {
			c, _ := privateTxFixture(t)
			sequenceTransport(t, c, mode)
			hint := sequenceHint
			if mode == "ambiguous" {
				hint += " " + hint
			}
			if mode == "overshoot" {
				hint = strings.Replace(hint, "expected 1", "expected 33", 1)
			}
			gas, flags, err := c.simulatePending(hint, signerAddress, "open-job", []string{deliveryID, "100"}, []string{"--model-id", "bench-text"}, 41, 43, privateOpenGasAdjustment, c.cfg.gasPriceRaw)
			if mode == "valid" {
				require.NoError(t, err)
				require.Equal(t, int64(1120), gas)
				require.Equal(t, []string{"--offline", "--account-number", "9", "--sequence", "1"}, flags)
			} else {
				require.Error(t, err)
				require.Zero(t, gas)
				require.Empty(t, flags)
			}
		})
	}
}

// Kill only the child gateway. Its command stub stops at a named boundary and
// exits when the test releases it, even if its parent is already gone. The end of
// the test removes the folder: a stub that has not seen the release ends with it.
func TestPrivateSigningKill(t *testing.T) {
	const child = "DENDRA_PENDING_CHILD"
	if dir := os.Getenv(child); dir != "" {
		runInterruptedSigner(t, dir)
		return
	}
	for _, target := range []string{"open-job", "settle-semantic"} {
		for _, phase := range []string{"before", "signed", "sent", "included"} {
			t.Run(target+"/"+phase, func(t *testing.T) {
				dir := t.TempDir()
				ledger := filepath.Join(dir, "ledger")
				cmd := exec.Command(os.Args[0], "-test.run=^TestPrivateSigningKill$")
				cmd.Env = append(os.Environ(), child+"="+dir, "PHASE="+phase, "TARGET="+target)
				var log bytes.Buffer
				cmd.Stdout = &log
				cmd.Stderr = &log
				require.NoError(t, cmd.Start())
				defer func() {
					_ = os.WriteFile(ledger+".end", nil, 0600)
					if cmd.ProcessState == nil {
						_ = cmd.Process.Kill()
						_ = cmd.Wait()
					}
				}()
				deadline := time.Now().Add(15 * time.Second)
				for {
					if _, err := os.Stat(ledger + ".stop"); err == nil {
						break
					}
					if time.Now().After(deadline) {
						_ = cmd.Process.Kill()
						_ = cmd.Wait()
						t.Fatal("missing kill point", log.String())
					}
					time.Sleep(10 * time.Millisecond)
				}
				require.NoError(t, cmd.Process.Kill())
				require.Error(t, cmd.Wait())
				require.NoError(t, os.WriteFile(ledger+".end", nil, 0600))
				root := filepath.Join(dir, "workload-receipts")
				r, err := readJobReservation(root, deliveryID)
				require.NoError(t, err)
				require.Equal(t, int64(43), r.Until)
				calls := 1
				if target == "settle-semantic" {
					calls = 2
				}
				require.Equal(t, calls, r.Calls)
				receipt := savedSettlementReceipt(t, dir)
				require.True(t, receipt.Interrupted)
				require.Equal(t, r.Until, receipt.DebitUntil)
				g := deliveryGateway(t, dir)
				deliveryNetwork(t, g, dir, true)
				idx := installSignerIndex(t, g.payer)
				idx.height = 43
				idx.settlement = target == "settle-semantic" && phase == "included"
				wantStatus := 410
				if target == "settle-semantic" {
					wantStatus = 200
				}
				for _, route := range []string{workloadPath, "/internal/workload/reconcile"} {
					require.Equal(t, wantStatus, deliveryPost(t, g, route).Code)
				}
				require.True(t, savedSettlementReceipt(t, dir).Interrupted)
				for suffix, want := range map[string]bool{".signed": phase != "before", ".sent": phase == "sent" || phase == "included", "": phase == "included"} {
					data, err := os.ReadFile(ledger + suffix)
					expected := ""
					if suffix == "" && target == "settle-semantic" {
						expected = "open-job\n"
					}
					if want {
						expected += target + "\n"
					}
					if expected != "" {
						require.NoError(t, err)
						require.Equal(t, expected, string(data))
					} else {
						require.ErrorIs(t, err, os.ErrNotExist)
					}
				}
				if target == "settle-semantic" {
					idx.height = 44
					cli := strings.Replace(deliveryCLI, "h=41; echo", "h=44; echo", 1)
					require.NoError(t, os.WriteFile(filepath.Join(dir, "dendrad"), []byte(cli), 0700))
					for range 2 {
						require.Equal(t, 200, deliveryRequest(t, g, "/internal/workload/settle", 46).Code)
					}
					requireSettlement(t, dir)
				}
			})
		}
	}
}

func runInterruptedSigner(t *testing.T, dir string) {
	t.Helper()
	g := deliveryGateway(t, dir)
	deliveryNetwork(t, g, dir, true)
	opening := os.Getenv("TARGET") == "open-job"
	script := strings.Replace(deliveryCLI, "set -eu", `set -eu
stop_at() {
 if [ "$PHASE" = "$1" ]; then
   : > "$DENDRA_TEST_TX_LOG.stop"
   while [ -d "${DENDRA_TEST_TX_LOG%/*}" ] && [ ! -e "$DENDRA_TEST_TX_LOG.end" ]; do sleep 0.02; done
   exit 0
 fi
}`, 1)
	if opening {
		sequenceTransport(t, g.payer, "valid")
		script = strings.Replace(script, `echo 'gas estimate: 1000'; exit 0`, `echo '`+sequenceHint+`' >&2; exit 1`, 1)
	}
	script = strings.Replace(script, `echo "$3" >> "$DENDRA_TEST_TX_LOG"`, `
   if [ "$3" = "$TARGET" ]; then
   if [ "$TARGET" = open-job ]; then
     case " $* " in *" --offline --account-number 9 --sequence 1 "*) ;; *) exit 2;; esac
   fi
   stop_at before
   echo "$3" >> "$DENDRA_TEST_TX_LOG.signed"
   stop_at signed
   echo "$3" >> "$DENDRA_TEST_TX_LOG.sent"
   stop_at sent
   fi
   echo "$3" >> "$DENDRA_TEST_TX_LOG"`, 1)
	script = strings.Replace(script, `"query tx") h=42`, `"query tx") if [ "$TARGET" = open-job ] || [ "$3" = "$B" ]; then stop_at included; fi; h=42`, 1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700))
	reply := deliveryPost(t, g, workloadPath)
	t.Fatalf("did not stop at %s: %s", os.Getenv("PHASE"), reply.Body.String())
}

func TestHaltedSignerKeepsAllowance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, idx := privateTxFixture(t)
		m := reserveFixture(t, c, deliveryID)
		require.NoError(t, m.persistSigningDeadline("open-job", c.cfg.homeDir, 43))
		require.NoError(t, c.consumeWorkload(m, signerAddress, "open-job", "100", 43))
		maximum := 100 + 4*c.cfg.gasReserve
		other := &txMeter{workloadID: "w1123456789abcdef0123456789abcdef", openingQuote: m.openingQuote}
		time.Sleep(10 * time.Minute)
		for _, head := range []int64{41, 42, 43} {
			idx.height = head
			for _, daily := range []bool{false, true} {
				c.cfg.dayBudget, c.cfg.totalBudget = 2*maximum, 2*maximum
				if daily {
					c.cfg.dayBudget--
				} else {
					c.cfg.totalBudget--
				}
				require.ErrorContains(t, c.reserveWorkload(other, 100), "signer budget")
			}
		}
		idx.height = 44
		idx.unavailable = true
		require.Error(t, c.reserveWorkload(other, 100))
		idx.unavailable = false
		require.NoError(t, c.reserveWorkload(other, 100))
	})
}

// A second copy can be refused while the first is still waiting for a block.
func TestPrivateCachedBroadcastKeepsReservation(t *testing.T) {
	for _, op := range []string{"open-job", "settle-semantic"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			g := deliveryGateway(t, dir)
			deliveryNetwork(t, g, dir, true)
			script := strings.Replace(deliveryCLI, "h=$A; [", `if [ "$3" = "`+op+`" ]; then
     echo '{"txhash":"'"$B"'","code":19,"codespace":"sdk"}'; exit 0
   fi
   h=$A; [`, 1)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700))
			deliveryPost(t, g, workloadPath)
			receipt := savedSettlementReceipt(t, dir)
			require.False(t, receipt.NoDebit)
			require.Contains(t, receipt.Hashes, strings.Repeat("B", 64))
			require.Equal(t, op == "open-job", receipt.OpeningUnknown)
			reserved, err := readJobReservation(filepath.Join(dir, "workload-receipts"), deliveryID)
			require.NoError(t, err)
			require.Equal(t, int64(43), reserved.Until)
		})
	}
}

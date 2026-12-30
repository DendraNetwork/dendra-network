package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func privateTxFixture(t *testing.T) (*chainClient, *signerIndex) {
	t.Helper()
	c := privateOpeningCLI(t, "ok")
	index, handler := signerIndexFixture(t, c)
	c.http.Transport = signerTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result(), nil
	})
	return c, index
}

func replacePrivateCLI(t *testing.T, old, replacement string) {
	t.Helper()
	path := filepath.Join(filepath.Dir(os.Getenv("GW_LOG")), "dendrad")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), old) != 1 {
		t.Fatal("the fake command no longer has the expected branch", old)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), old, replacement, 1)), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestPrivateGasEnvelope(t *testing.T) {
	for _, tt := range []struct {
		name, op            string
		simulated, included int64
		limit, fee          int64
		class               txClass
	}{
		{"opening growth", "open-job", 4000000, 4000000 + 64*7000 + 32000, 4480000, 11200, txIncludedOK},
		{"opening out of gas", "open-job", 4000000, 4480001, 4480000, 11200, txIncludedFailed},
		{"anchored settlement", "settle-semantic", 119250, 131175, 131175, 328, txIncludedOK},
		{"settlement out of gas", "settle-semantic", 119250, 131176, 131175, 328, txIncludedFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := privateTxFixture(t)
			c.cfg.gasReserve = 20000
			m := reserveFixture(t, c, deliveryID)
			if tt.op == "settle-semantic" {
				if err := c.openJobMetered(deliveryID, 100, "payer", "bench-text", m); err != nil {
					t.Fatal(err)
				}
				m.delivery = &privateDelivery{Model: "bench-text", Answer: "42"}
			}
			t.Setenv("GW_SIM_USED", fmt.Sprint(tt.simulated))
			t.Setenv("GW_INCLUDED_USED", fmt.Sprint(tt.included))
			replacePrivateCLI(t, `echo "gas estimate: ${GW_GAS:-91234}" >&2`, `for a in "$@"; do if [ "${prev:-}" = "--gas-adjustment" ]; then adj="$a"; fi; prev="$a"; done; echo "$GW_SIM_USED $adj" | awk '{printf "gas estimate: %d\n", $1 * $2}' >&2`)
			replacePrivateCLI(t, `if [ "$1 $2" = "query tx" ]; then
  case "$GW_TX" in`, `if [ "$1 $2" = "query tx" ]; then
  read -r code gas < "$GW_LOG.included"
  fee=$(((gas+399)/400))
  reason=""
  [ "$code" -eq 0 ] || reason="out of gas"
  echo '{"txhash":"'"$H"'","height":"42","code":'"$code"',"raw_log":"'"$reason"'","tx":{"auth_info":{"fee":{"amount":[{"denom":"udndr","amount":"'"$fee"'"}]}}}}'
  exit 0
  case "$GW_TX" in`)
			replacePrivateCLI(t, `case "$GW_TX" in
  check)`, `for a in "$@"; do if [ "${prev:-}" = "--gas" ]; then gas="$a"; fi; prev="$a"; done
code=0
[ "$gas" -ge "$GW_INCLUDED_USED" ] || code=11
echo "$code $gas" > "$GW_LOG.included"
case "$GW_TX" in
  check)`)
			if tt.op == "open-job" {
				_ = c.openJobMetered(deliveryID, 100, "payer", "bench-text", m)
			} else {
				_, _ = c.settleMetered(deliveryID, 100, "payer", 8000, m)
			}
			rows := m.records()
			wantCalls := 1
			if tt.op == "settle-semantic" {
				wantCalls++
			}
			log, _ := os.ReadFile(os.Getenv("GW_LOG"))
			if len(rows) != wantCalls || rows[len(rows)-1].class != tt.class || rows[len(rows)-1].fee != tt.fee ||
				!strings.Contains(string(log), fmt.Sprintf("--gas %d --gas-prices", tt.limit)) || m.reservation.Calls != wantCalls {
				t.Fatalf("want gas=%d fee=%d class=%v calls=%d, got records=%+v reservation=%+v\n%s", tt.limit, tt.fee, tt.class, wantCalls, rows, m.reservation, log)
			}
		})
	}
}

func TestPrivateSequenceWait(t *testing.T) {
	for _, mode := range []string{"concurrent", "dropped", "restart"} {
		t.Run(mode, func(t *testing.T) {
			c, index := privateTxFixture(t)
			m := reserveFixture(t, c, deliveryID)
			if err := c.openJobMetered(deliveryID, 100, "payer", "bench-text", m); err != nil {
				t.Fatal(err)
			}
			m.delivery = &privateDelivery{Model: "bench-text", Answer: "42"}
			root := filepath.Join(c.cfg.homeDir, "workload-receipts")
			lockPrivateBenchJob(t, root, deliveryID)
			replyPath := filepath.Join(root, deliveryID, "reply")
			before, err := os.ReadFile(replyPath)
			if err != nil {
				t.Fatal(err)
			}
			log := os.Getenv("GW_LOG")
			ledger := log + ".ledger"
			t.Setenv("DENDRA_TEST_TX_LOG", ledger)
			if err := os.WriteFile(ledger, []byte("open-job\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GW_SEQUENCE_MODE", mode)
			if mode != "dropped" {
				index.height = 43
			}
			t.Setenv("GW_SEQUENCE_HEAD", fmt.Sprint(index.height))
			replacePrivateCLI(t, `"height":"41","work"`, `"height":"'"$h"'","work"`)
			replacePrivateCLI(t, `then echo '{"height"`, `then h="$GW_SEQUENCE_HEAD"; [ ! -e "$DENDRA_TEST_TX_LOG.advanced" ] || h=44; echo '{"height"`)
			replacePrivateCLI(t, `case " $* " in *" --dry-run "*)`, `case " $* " in *" --dry-run "*)
  if [ "$3" = "settle-semantic" ] && [ -e "$GW_LOG.pending" ] && [ ! -e "$DENDRA_TEST_TX_LOG.advanced" ]; then
    : > "$GW_LOG.mismatch"
    echo 'account sequence mismatch, expected 2, got 1: incorrect account sequence' >&2
    exit 1
  fi`)
			replacePrivateCLI(t, `case "$GW_TX" in
  check)`, `if [ "$3" = "open-job" ]; then
  : > "$GW_LOG.pending"
  if [ "$GW_SEQUENCE_MODE" = "dropped" ]; then echo 'Error: post failed: EOF' >&2; exit 1; fi
fi
case "$GW_TX" in
  check)`)
			replacePrivateCLI(t, `if [ "$1 $2" = "query tx" ]; then`, `if [ "$1 $2" = "query tx" ]; then
  if [ -e "$GW_LOG.pending" ] && [ ! -e "$DENDRA_TEST_TX_LOG.advanced" ]; then
    while [ -d "${DENDRA_TEST_TX_LOG%/*}" ] && [ ! -e "$DENDRA_TEST_TX_LOG.advanced" ]; do sleep 0.02; done
  fi`)
			other := reserveFixture(t, c, "w1123456789abcdef0123456789abcdef")
			lockPrivateBenchJob(t, root, other.workloadID)
			other.openingQuote = func() (int64, error) { return index.height + 1, nil }
			first := make(chan error, 1)
			firstDone := make(chan struct{})
			go func(c *chainClient) {
				defer close(firstDone)
				first <- c.openJobMetered(other.workloadID, 100, "payer", "bench-text", other)
			}(c)
			defer func() {
				_ = os.WriteFile(ledger+".advanced", nil, 0600)
				<-firstDone
			}()
			waitPrivateBenchFile(t, log+".pending")
			if mode == "restart" {
				restarted := newChainClient(c.cfg, c.logf)
				restarted.chainIDv = c.chainIDv
				restarted.http.Transport = c.http.Transport
				c = restarted
				prior, err := readJobReservation(root, deliveryID)
				if err != nil {
					t.Fatal(err)
				}
				m.reservation = &prior
			}
			type answer struct {
				out *settleOut
				err error
			}
			settled := make(chan answer, 1)
			settledDone := make(chan struct{})
			go func() {
				defer close(settledDone)
				out, err := c.settleMetered(deliveryID, 100, "payer", 8000, m)
				settled <- answer{out, err}
			}()
			defer func() {
				_ = os.WriteFile(ledger+".advanced", nil, 0600)
				<-settledDone
			}()
			waitPrivateBenchFile(t, log+".mismatch")
			prior, err := readJobReservation(root, deliveryID)
			if err != nil || prior.Calls != 1 {
				t.Fatal("failed simulation spent a settlement slot", prior, err)
			}
			still, err := os.ReadFile(replyPath)
			if err != nil || string(still) != string(before) {
				t.Fatal("failed simulation changed the durable signing intent", string(still), err)
			}
			if err := os.WriteFile(ledger+".advanced", nil, 0600); err != nil {
				t.Fatal(err)
			}
			result := <-settled
			if err := <-first; (err != nil) != (mode == "dropped") {
				t.Fatal("unexpected preceding broadcast result", err)
			}
			spent, err := readJobReservation(root, other.workloadID)
			if err != nil || spent.Calls != 1 {
				t.Fatal("preceding broadcast lost its durable slot", spent, err)
			}
			if mode == "dropped" && other.records()[0].class != txUnknown {
				t.Fatal("ambiguous broadcast was treated as unsent", other.records())
			}
			raw, _ := os.ReadFile(log)
			if result.err != nil || !result.out.Settled || m.reservation.Calls != 2 || m.debitUntil != 46 ||
				strings.Count(string(raw), "tx jobs settle-semantic") != 3 {
				t.Fatalf("settlement did not survive the sequence transition: result=%+v err=%v meter=%+v\n%s", result.out, result.err, m, raw)
			}
		})
	}
}

func TestPrivateOpeningRequotesAfterSimulation(t *testing.T) {
	c, _ := privateTxFixture(t)
	m := reserveFixture(t, c, deliveryID)
	log := os.Getenv("GW_LOG")
	ledger := log + ".ledger"
	t.Setenv("DENDRA_TEST_TX_LOG", ledger)
	m.openingQuote = func() (int64, error) {
		if _, err := os.Stat(ledger + ".advanced"); err == nil {
			return 45, nil
		}
		return 42, nil
	}
	replacePrivateCLI(t, `case " $* " in *" --dry-run "*)`, `case " $* " in *" --dry-run "*)
  : > "$DENDRA_TEST_TX_LOG.advanced"`)
	err := c.openJobMetered(deliveryID, 100, "payer", "bench-text", m)
	raw, readErr := os.ReadFile(log)
	var dry, signed []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "tx jobs open-job ") {
			if strings.Contains(line, "--dry-run") {
				dry = append(dry, line)
			} else {
				signed = append(signed, line)
			}
		}
	}
	if err != nil || readErr != nil || len(dry) != 2 || len(signed) != 1 || m.reservation.Calls != 1 ||
		!strings.Contains(dry[0], "--timeout-height 42 ") || !strings.Contains(dry[1], "--timeout-height 45 ") ||
		!strings.Contains(signed[0], "--timeout-height 45 ") {
		t.Fatalf("opening failed to simulate again at the fresh quote: %v %v\n%s", err, readErr, raw)
	}
}

func lockPrivateBenchJob(t *testing.T, root, id string) {
	t.Helper()
	lock, busy, err := lockWorkloadJournal(filepath.Join(root, id))
	if err != nil || busy {
		t.Fatal("cannot lock fixture job", id, busy, err)
	}
	t.Cleanup(func() { _ = lock.Close() })
}

func waitPrivateBenchFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("fake transaction did not reach", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

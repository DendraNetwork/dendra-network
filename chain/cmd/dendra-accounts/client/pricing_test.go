package main

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestWorkloadPricingSettings(t *testing.T) {
	for _, setting := range []struct {
		key, low, high, below, above string
	}{
		{"DENDRA_WORKLOAD_TARGET_PERCENT", "1", "100", "0", "101"},
		{"DENDRA_WORKLOAD_JOBS_PER_MINER", "1", "20000", "0", "20001"},
		{"DENDRA_GAS_RESERVE_UDNDR", "1000", "50000", "999", "50001"},
	} {
		t.Run(setting.key, func(t *testing.T) {
			env := goodEnv(t)
			for _, value := range []string{"", "1.5", setting.below, setting.above, setting.low, setting.high} {
				t.Run(value, func(t *testing.T) {
					env[setting.key] = value
					_, err := loadConfig(envOf(env))
					valid := value == setting.low || value == setting.high
					if valid && err != nil || !valid && (err == nil || !strings.Contains(err.Error(), setting.key)) {
						t.Fatalf("%s=%q: %v", setting.key, value, err)
					}
				})
			}
		})
	}
}

func TestWorkloadTargetEscrow(t *testing.T) {
	for _, tc := range []struct {
		name                string
		memory, rate, floor int64
		percent, jobs       string
		ceiling, day, total int64
		want                int64
	}{
		{"8gb", 8192, 500000, 500, "50", "168", 2186, 6186, 6186, 2186},
		{"12gb", 12288, 1000000, 1000, "50", "168", 20000, 30000, 30000, 4372},
		{"24gb", 24576, 2000000, 2000, "50", "168", 20000, 30000, 30000, 8743},
		{"32gb", 32768, 2000000, 2000, "50", "168", 20000, 30000, 30000, 8743},
		{"48gb", 49152, 3000000, 3000, "50", "168", 20000, 30000, 30000, 13115},
		{"new class", 8193, 500000, 500, "50", "168", 20000, 30000, 30000, 2186},
		{"quote wins", 8192, 500000, 4000, "50", "168", 20000, 30000, 30000, 4000},
		{"different policy", 8192, 500000, 500, "25", "300", 20000, 30000, 30000, 612},
		{"escrow ceiling", 8192, 500000, 500, "50", "168", 2185, 30000, 30000, 0},
		{"daily cap", 8192, 500000, 500, "50", "168", 20000, 6185, 30000, 0},
		{"lifetime cap", 8192, 500000, 500, "50", "168", 20000, 30000, 6185, 0},
		{"unrepresentable escrow", 24576, 9223372036854775807, 2000, "100", "1", 20000, 30000, 30000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, g, dir := stepSetup(t, "10000000", measuredAnswer, 200)
			env := goodEnv(t)
			env["DENDRA_WORKLOAD_GATEWAY"] = w.cfg.gateway
			env["DENDRA_WORKLOAD_REST"] = w.cfg.rest
			env["DENDRA_WORKLOAD_DATA_DIR"] = dir
			env["DENDRA_WORKLOAD_TARGET_PERCENT"] = tc.percent
			env["DENDRA_WORKLOAD_JOBS_PER_MINER"] = tc.jobs
			env["DENDRA_FEE"] = strconv.FormatInt(tc.ceiling, 10)
			env["DENDRA_WORKLOAD_DAY_BUDGET_UDNDR"] = strconv.FormatInt(tc.day, 10)
			env["DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR"] = strconv.FormatInt(tc.total, 10)
			var err error
			w.cfg, err = loadConfig(envOf(env))
			if err != nil {
				t.Fatal(err)
			}
			if tc.rate == math.MaxInt64 {
				c := w.cfg
				c.fee = math.MaxInt64 - 4000
				m := candidate{Class: "text-24gb", Kind: "text", Floor: tc.floor, priceIn: 1, priceOut: tc.rate}
				if fee, ok := c.escrow(m, 1, 256); ok {
					t.Fatalf("overflowing target was accepted as escrow %d", fee)
				}
			}
			installTestApproval(t, w)
			registry := fmt.Sprintf(`{"height":"41","embedder":{"model":{"id":"vec"}},"work":[{"model":{"id":"m","kind":"MODEL_KIND_TEXT","min_mem_mb":"%d","price_in_per_mtok_udndr":"1","price_out_per_mtok_udndr":"%d","min_job_fee_udndr":"%d"}}]}`, tc.memory, tc.rate, tc.floor)
			var sentFee string
			base := w.http.Transport
			w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/current_models") {
					out := httptest.NewRecorder()
					fmt.Fprint(out, registry)
					return out.Result(), nil
				}
				if strings.HasSuffix(r.URL.Path, "/chat/completions") {
					sentFee = r.Header.Get("X-Dendra-Fee")
				}
				return base.RoundTrip(r)
			})
			sent, err := w.step(context.Background())
			if err != nil || sent != (tc.want > 0) {
				t.Fatalf("sent %v, escrow %q, error %v", sent, sentFee, err)
			}
			if !sent {
				if g.calls.Load() != 0 {
					t.Fatal("sent a job outside an admission cap")
				}
				return
			}
			reserved, err := loadState(filepath.Join(dir, "state.json"))
			if err != nil || reserved.Reservation != tc.want+4000 {
				t.Fatalf("reserved %d, error %v", reserved.Reservation, err)
			}
			if sentFee != strconv.FormatInt(tc.want, 10) || g.body.Load().(map[string]any)["max_tokens"] != float64(256) {
				t.Fatalf("sent escrow %q and request %v", sentFee, g.body.Load())
			}
			if tool := os.Getenv("DENDRA_WORKLOAD_HOST_PRICING_TEST"); tool != "" {
				cmd := exec.Command("bash", "-c", `source <(sed '$d' "$1"); inputs=$(quote_inputs ../../) && quote_job <(printf '%s' "$inputs") 256 1000 "$2" "$3"`, "pricing-test", tool, tc.percent, tc.jobs)
				cmd.Stdin = strings.NewReader(registry)
				out, err := cmd.Output()
				if err != nil || strings.TrimSpace(string(out)) != sentFee {
					t.Fatalf("host quote %q, driver escrow %q, error %v", out, sentFee, err)
				}
			}
		})
	}
}

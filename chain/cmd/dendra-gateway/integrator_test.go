package main

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestIntegratorTrialExample(t *testing.T) {
	python := os.Getenv("DENDRA_TRIAL_SDK_PYTHON")
	if python == "" {
		t.Skip("set DENDRA_TRIAL_SDK_PYTHON to a Python with the chat-completions client installed")
	}
	g, jobs := freeGateway(t, map[string]string{
		"DENDRA_FREE_UDNDR_DAY": "4000", "DENDRA_FREE_MAX_FEE_UDNDR": "1500",
		"DENDRA_MAX_PROMPT_CHARS": "4096", "DENDRA_FREE_TOK_IP": "1000",
	})
	// A model listed before the free model must be skipped by the SDK example.
	jobs.infos[0], jobs.infos[2] = jobs.infos[2], jobs.infos[0]
	srv := httptest.NewServer(g)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-c", `
import html
from pathlib import Path
import re

page = Path("../../../sites/docs/index.html").read_text(encoding="utf-8")
def snippet(id):
    match = re.search(fr'<pre id="{id}">(.*?)</pre>', page, re.S)
    assert match, f"missing example: {id}"
    return html.unescape(re.sub(r"<[^>]+>", "", match[1]))

setup = snippet("free-token-snippet")
example = snippet("trial-client-example")
assert len(example.strip().splitlines()) == 3, "the SDK call must fit in three lines"
exec(setup)
assert call("/free/status")["open"] is True
exec(example)
try:
    exec(example)
except Exception as exc:
    assert getattr(exc, "status_code", None) == 429 and getattr(exc, "code", None) == "free_budget_daily", exc
else:
    raise AssertionError("an exhausted trial budget let another request through")
status = call("/free/status")
assert status["open"] is False and status["reason"] == "free_budget_daily", status
`)
	cmd.Env = append(os.Environ(), "GATEWAY="+srv.URL, "NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1")
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != jobs.answer {
		t.Fatalf("the page did not complete its trial: %v\n%s", err, out)
	}
	if jobs.callCount() != 1 {
		t.Fatalf("the trial used the job engine %d times, want one", jobs.callCount())
	}
}

func TestIntegratorTrialStatusMinimumReservation(t *testing.T) {
	const exact = "3400"
	for _, tc := range []struct {
		name, budget, reason string
		balance              int64
		withoutModels        bool
	}{
		{"exact", exact, "", 3400, false},
		{"daily", "3399", "free_budget_daily", 3400, false},
		{"balance", exact, "free_budget_empty", 3399, false},
		{"models", exact, "models_unavailable", 3400, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, jobs := freeGateway(t, map[string]string{"DENDRA_FREE_UDNDR_DAY": tc.budget})
			jobs.balance = tc.balance
			if tc.withoutModels {
				jobs.infos = nil
			} else {
				jobs.infos[0], jobs.infos[1] = jobs.infos[1], jobs.infos[0]
			}
			const remote = "203.0.113.7:4000"
			code, status := serveFree(g, "GET", "/v1/free/status", "", remote, nil)
			if code != 200 || status["reason"] != tc.reason || status["open"] != (tc.reason == "") {
				t.Fatalf("status=%d body=%v, want reason %q", code, status, tc.reason)
			}
		})
	}
}

func TestIntegratorTrialStatusRefreshesBalanceAfterSpend(t *testing.T) {
	g, jobs := freeGateway(t, nil)
	jobs.balance = 3400
	const remote = "203.0.113.7:4000"
	_, status := serveFree(g, "GET", "/v1/free/status", "", remote, nil)
	if status["open"] != true {
		t.Fatalf("opening status: %v", status)
	}
	code, doc := askFree(g, takeToken(t, g, remote), "text-8gb", remote)
	if code != 200 {
		t.Fatalf("trial request: %d %v", code, doc)
	}
	jobs.balance -= 2012
	_, status = serveFree(g, "GET", "/v1/free/status", "", remote, nil)
	if status["open"] != false || status["reason"] != "free_budget_empty" {
		t.Fatalf("status after spend: %v", status)
	}
}

func TestIntegratorSimulationRefusalStopsBeforeBroadcast(t *testing.T) {
	chain := verdictFixture(t, "simrefused")
	t.Setenv("GW_SIM_REFUSAL", "Error: rpc error: code = Unknown desc = "+strings.Repeat("x", 140)+
		": failed to execute message; message index: 0: "+
		"fee too high for the optimistic Nash equilibrium: no miner that could be drawn stakes enough over its open jobs, lower the fee")
	g := wholeGateway(t)
	g.jobs.(*networkJobs).chain = chain
	response := serveContract(g, `{"model":"dendra","messages":[{"role":"user","content":"hi"}]}`)
	got := response.Body.String()
	if response.Code != 502 || !strings.Contains(got, `"code":"no_covering_miner"`) {
		t.Fatalf("status=%d body=%s", response.Code, got)
	}
	if g.quota.glob != 0 {
		t.Fatalf("simulation kept the quota at %d", g.quota.glob)
	}
	log, err := os.ReadFile(os.Getenv("GW_LOG"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(log), "\n") {
		if strings.HasPrefix(line, "tx jobs open-job ") && !strings.Contains(line, "--dry-run") {
			t.Fatalf("the refused transaction was broadcast: %s", line)
		}
	}

	t.Run("public trial", func(t *testing.T) {
		g, jobs := freeGateway(t, nil)
		meter := &txMeter{}
		jobs.err = chain.openJobMetered("job-integrator", 1000, "payer", "text-8gb", meter)
		jobs.recs = meter.records()
		const addr = "203.0.113.7:4000"
		status, reply := askFree(g, takeToken(t, g, addr), "text-8gb", addr)
		if status != 502 || errCode(reply) != "no_covering_miner" {
			t.Fatalf("the trial gave %d %v", status, reply)
		}
		if spent, todayHeld, held, _ := g.quota.budgetState(); spent != 0 || todayHeld != 0 || held != 0 {
			t.Fatalf("the trial kept spent=%d todayHeld=%d held=%d after a simulation refusal", spent, todayHeld, held)
		}
	})
}

func TestIntegratorOpeningRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, log, code, message string
	}{
		{"work", `job refused: 0 miner(s) serving model text-a and embedder embed-a in the pool this job would freeze, 1 needed (min_model_pool)`,
			"work_pool_unavailable", "enough eligible miners serving the requested model and its embedding model"},
		{"jury", `job refused: 0 eligible miner(s) (and present, when availability windows are armed) in the pool this job would freeze`,
			"jury_pool_unavailable", "enough eligible audit participants"},
		{"minimum", `fee 12 below the minimum job fee 1200 of model text-a`,
			"job_fee_below_minimum", "below the minimum for the requested model"},
		{"coverage", `fee too high for the optimistic Nash equilibrium: no miner that could be drawn stakes enough over its open jobs, lower the fee`,
			"no_covering_miner", "found no eligible miner that could cover this fee together with its open jobs"},
		{"other", `upstream said private-details`, "no_result", "please retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := modelFixtureWith(t, enforcedParams, workDoc("text-a"))
			t.Setenv("GW_OPENJOB_REFUSE", tc.log)
			g := wholeGateway(t)
			response := serveContract(g, `{"model":"text-a","messages":[{"role":"user","content":"hi"}]}`)
			body := response.Body.String()
			if response.Code != 502 || !strings.Contains(body, `"code":"`+tc.code+`"`) ||
				!strings.Contains(body, tc.message) || strings.Contains(body, "private-details") ||
				strings.Contains(body, "lower the fee") {
				t.Fatalf("status=%d body=%s", response.Code, body)
			}
			if n := len(f.calls(openJobPrefix)); n != 1 {
				t.Fatalf("open-job ran %d time(s), want one", n)
			}
		})
	}
}

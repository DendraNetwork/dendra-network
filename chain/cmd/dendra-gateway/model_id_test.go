package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Bench of the model id the gateway passes to open-job. The chain refuses an open-job without a
// model id when its model registry is enforced, and refuses one with a model id when it is not
// (x/jobs/keeper/job_models.go::jobModelsAt), so the gateway reads enforce_model_registry before
// any escrow and acts on it. The Python client holds the same cases
// (services/tests/test_open_job_model_id.py).

// fakeChain is a dendrad on the PATH that logs each argv, answers `query jobs params` with the
// given text and `query modelregistry current-models` with GW_MODELS (either one fails when it
// is the marker "FAIL") and answers every transaction and every transaction query with an
// included, accepted transaction, except an open-job when GW_OPENJOB_REFUSE is set: that one is
// rejected by the chain (code 4) with the text in GW_OPENJOB_REFUSE.
type fakeChain struct {
	chain *chainClient
	cfg   *config
	log   string
}

const fakeDendradScript = `#!/bin/sh
echo "$*" >> "$GW_LOG"
if [ "$1 $2 $3" = "query jobs params" ]; then
  if [ "$GW_PARAMS" = "FAIL" ]; then echo "node down" >&2; exit 1; fi
  echo "$GW_PARAMS"
  exit 0
fi
if [ "$1 $2 $3" = "query modelregistry current-models" ]; then
  if [ "$GW_MODELS" = "FAIL" ]; then echo "node down" >&2; exit 1; fi
  echo "$GW_MODELS"
  exit 0
fi
if [ "$1 $2 $3" = "tx jobs open-job" ] && [ -n "$GW_OPENJOB_REFUSE" ]; then
  echo '{"txhash":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","code":4,"raw_log":"'"$GW_OPENJOB_REFUSE"'"}'
  exit 0
fi
echo '{"txhash":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","height":"1"}'
`

// workDoc is a current-models answer with the given work model ids, and a judge and an embedder
// in force: the two kinds a job cannot be opened on.
func workDoc(ids ...string) string {
	rows := make([]string, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, `{"model":{"id":"`+id+`","kind":"MODEL_KIND_TEXT"},"total_size_bytes":"1"}`)
	}
	return `{"height":"100","work":[` + strings.Join(rows, ",") + `],` +
		`"judge":{"model":{"id":"judge-1","kind":"MODEL_KIND_JUDGE"}},` +
		`"embedder":{"model":{"id":"embed-1","kind":"MODEL_KIND_EMBEDDING"}}}`
}

// modelFixture is the fake chain with the work models the older cases name.
func modelFixture(t *testing.T, params string) *fakeChain {
	t.Helper()
	longest := "A" + strings.Repeat("b._:/-9", 18) + "c"
	return modelFixtureWith(t, params, workDoc("qwen2.5-7b:q4_k_m", "m", "m1", longest))
}

func modelFixtureWith(t *testing.T, params, models string) *fakeChain {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(fakeDendradScript), 0700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "argv.log")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GW_LOG", log)
	t.Setenv("GW_PARAMS", params)
	t.Setenv("GW_MODELS", models)
	t.Setenv("GW_OPENJOB_REFUSE", "")
	cfg := &config{chainRead: "cli", env: envReader(nil)}
	chain := newChainClient(cfg, func(string, ...any) {})
	chain.chainIDv = gasTestnetChainID // the one chain where no gas price is sent
	return &fakeChain{chain: chain, cfg: cfg, log: log}
}

// calls are the logged argv lines that start with prefix.
func (f *fakeChain) calls(prefix string) []string {
	raw, err := os.ReadFile(f.log)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.HasPrefix(line, prefix) {
			out = append(out, line)
		}
	}
	return out
}

const openJobPrefix = "tx jobs open-job"

func TestModelIDEnforcedPassesModelIDToOpenJob(t *testing.T) {
	for _, params := range []string{
		`{"params":{"enforce_model_registry":true}}`,
		`{"enforce_model_registry":true}`,
		`{"params":{"enforceModelRegistry":true,"verification_mode":"1"}}`,
	} {
		f := modelFixture(t, params)
		served, err := f.chain.openJobModel("job1", 500, "payer", "qwen2.5-7b:q4_k_m", nil)
		if err != nil || served != "qwen2.5-7b:q4_k_m" {
			t.Fatalf("params %s: served %q, err %v", params, served, err)
		}
		calls := f.calls(openJobPrefix)
		if len(calls) != 1 {
			t.Fatalf("params %s: open-job ran %d times", params, len(calls))
		}
		line := calls[0]
		flag, terminator := strings.Index(line, " --model-id qwen2.5-7b:q4_k_m "), strings.Index(line, " -- ")
		if flag < 0 || terminator < 0 || flag > terminator || !strings.HasSuffix(line, " -- job1 500") {
			t.Fatalf("params %s: --model-id is not a flag of the command: %q", params, line)
		}
	}
}

func TestModelIDEnforcedWithoutUsableModelIsRefusedBeforeEscrow(t *testing.T) {
	models := []string{"", modelID, "-m", "--yes", "a b", "m\n", "中", "m;rm", strings.Repeat("x", maxModelIDLen+1)}
	for _, model := range models {
		f := modelFixture(t, `{"params":{"enforce_model_registry":true}}`)
		err := f.chain.openJob("job1", 500, "payer", model)
		refused, ok := modelRefusal(err)
		if !ok {
			t.Fatalf("model %q: err=%v, want a refusal of the model", model, err)
		}
		var before *beforeEscrowError
		if !errors.As(err, &before) {
			t.Fatalf("model %q: the refusal is not marked before escrow", model)
		}
		if n := len(f.calls(openJobPrefix)); n != 0 {
			t.Fatalf("model %q: open-job ran %d time(s)", model, n)
		}
		if model == "" || model == modelID {
			if !strings.Contains(refused.msg, "dendrad query modelregistry current-models") {
				t.Fatalf("model %q: the message does not say where the models are read: %s", model, refused.msg)
			}
		}
	}
}

func TestModelIDLongestIDIsPassed(t *testing.T) {
	longest := "A" + strings.Repeat("b._:/-9", 18) + "c"
	if len(longest) != maxModelIDLen {
		t.Fatalf("fixture is %d long", len(longest))
	}
	f := modelFixture(t, `{"params":{"enforce_model_registry":true}}`)
	if err := f.chain.openJob("job1", 500, "payer", longest); err != nil {
		t.Fatal(err)
	}
	if got := f.calls(openJobPrefix); len(got) != 1 || !strings.Contains(got[0], " --model-id "+longest+" ") {
		t.Fatalf("calls=%q", got)
	}
}

func TestModelIDNotEnforcedPassesNoFlagAndKeepsTheArgv(t *testing.T) {
	const today = "tx jobs open-job --from payer --keyring-backend test --chain-id dendra-testnet --yes --output json -- job1 500"
	for _, params := range []string{`{"params":{}}`, `{}`, `{"params":{"enforce_model_registry":false}}`,
		`{"enforceModelRegistry":false}`, `{"params":{"verification_mode":"1"}}`} {
		for _, model := range []string{"", "m", modelID} {
			f := modelFixture(t, params)
			served, err := f.chain.openJobModel("job1", 500, "payer", model, nil)
			if err != nil || served != modelID {
				t.Fatalf("params %s model %q: served %q, err %v", params, model, served, err)
			}
			if got := f.calls(openJobPrefix); len(got) != 1 || got[0] != today {
				t.Fatalf("params %s model %q: argv changed: %q", params, model, got)
			}
		}
	}
}

func TestModelIDUnreadableParamsAreAnErrorBeforeEscrowNeverAFalse(t *testing.T) {
	for _, params := range []string{"FAIL", "not json", "[]", `{"params":null}`, `{"params":[]}`,
		`{"enforce_model_registry":null}`, `{"params":{"enforce_model_registry":"true"}}`,
		`{"params":{"enforce_model_registry":1}}`, `{"enforceModelRegistry":[]}`} {
		f := modelFixture(t, params)
		err := f.chain.openJob("job1", 500, "payer", "m")
		var before *beforeEscrowError
		if !errors.As(err, &before) {
			t.Fatalf("params %s: err=%v, want an error before escrow", params, err)
		}
		if _, isModel := modelRefusal(err); isModel {
			t.Fatalf("params %s: the caller's model was blamed for a chain read", params)
		}
		if n := len(f.calls(openJobPrefix)); n != 0 {
			t.Fatalf("params %s: open-job ran %d time(s)", params, n)
		}
	}
}

// The gateway, whole: a request that names the alias on an enforcing chain is answered 400 with
// what to name, the free-tier quota is handed back, and no escrow was attempted.
func TestModelIDGatewayRefusesTheAliasBeforeAnyEscrow(t *testing.T) {
	f := modelFixture(t, `{"params":{"enforce_model_registry":true}}`)
	cfg, err := loadConfig(envReader(map[string]string{
		"DENDRA_FREE_TIER": "1", "DENDRA_OUT_ALLOW": "32", "DENDRA_CHAIN_READ": "cli",
	}))
	if err != nil {
		t.Fatal(err)
	}
	g := newGateway(cfg, func(string, ...any) {})
	chain := newChainClient(cfg, func(string, ...any) {})
	chain.chainIDv = gasTestnetChainID // the one chain where no gas price is sent
	g.jobs, g.filter = &networkJobs{cfg: cfg, chain: chain, logf: func(string, ...any) {}}, nil
	for _, body := range []string{`{"model":"dendra-network"}`, `{"model":""}`, `{}`, `{"model":7}`} {
		response := serveContract(g, body)
		text := response.Body.String()
		if response.Code != 400 || !strings.Contains(text, `"code":"model_not_accepted"`) ||
			!strings.Contains(text, "current-models") || !strings.Contains(text, "invalid_request_error") {
			t.Fatalf("body %s: status=%d %s", body, response.Code, text)
		}
		if g.quota.glob != 0 {
			t.Fatalf("body %s: the quota kept %d", body, g.quota.glob)
		}
	}
	if n := len(f.calls(openJobPrefix)); n != 0 {
		t.Fatalf("open-job ran %d time(s)", n)
	}
}

// The request's model reaches the job engine as it was written; a value that is not a string names
// no model.
func TestModelIDRequestModelReachesTheJobEngine(t *testing.T) {
	for _, item := range []struct{ body, want string }{
		{`{"model":"m1"}`, "m1"}, {`{"model":"m1","max_tokens":5}`, "m1"}, {`{"model":7}`, ""}, {`{"model":null}`, ""}, {`{}`, ""},
	} {
		g, jobs := contractGateway(t)
		if response := serveContract(g, item.body); response.Code != 200 {
			t.Fatalf("body %s: status=%d", item.body, response.Code)
		}
		if jobs.calls != 1 || jobs.model != item.want {
			t.Fatalf("body %s: calls=%d model=%q, want %q", item.body, jobs.calls, jobs.model, item.want)
		}
	}
}

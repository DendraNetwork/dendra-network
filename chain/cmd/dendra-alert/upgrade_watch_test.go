package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpgradePresencePauseAndResume(t *testing.T) {
	for _, skipBlocks := range []bool{false, true} {
		t.Run(fmt.Sprint("skip-blocks-", skipBlocks), func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "upgrade-info.json")
			if err := os.WriteFile(marker, []byte(`{"name":"upgrade","height":100}`), 0600); err != nil {
				t.Fatal(err)
			}
			skip := map[string]bool{}
			for _, name := range checkNames {
				skip[name] = name != "payout" && name != "blocks"
			}
			skip["blocks"] = skipBlocks
			a := newApp(config{dir: dir, mainnet: true, planHeight: 100, planGraceH: 1, planName: "upgrade", upgradeInfo: marker, skip: skip,
				rpcURL: "http://rpc.invalid", restURL: "http://rest.invalid", readS: 5}, io.Discard)
			now := time.Now()
			a.now = func() time.Time { return now }
			height, reads := 100, 0
			a.client.Transport = boardWorkloadTransport(func(req *http.Request) (*http.Response, error) {
				var body string
				switch req.URL.Path {
				case "/status":
					body = rpcJSON(fmt.Sprint(height), now.Format(time.RFC3339), false)
				case "/dendra/emission/v1/params":
					reads++
					body = `{"params":{"model":"EMISSION_MODEL_PRESENCE","epoch_blocks":"100"}}`
				default:
					t.Fatalf("unexpected read %s", req.URL.Path)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			model := "EMISSION_MODEL_PRESENCE"
			events := "[]"
			a.runCmd = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if args[4] == "emission" {
					return []byte(`{"params":{"model":"` + model + `","epoch_blocks":"100"}}`), nil
				}
				if args[4] != "block-results" || args[5] != "100" {
					t.Fatalf("unexpected payout read %v", args)
				}
				return []byte(`{"height":100,"finalize_block_events":` + events + "}"), nil
			}
			st := newState()
			payout := func() checkResult {
				for _, r := range a.evaluate(t.Context(), &st) {
					if r.name == "payout" {
						return r.res
					}
				}
				t.Fatal("payout check missing")
				return checkResult{}
			}
			if r := payout(); !r.paused || reads != 0 || len(r.Findings) != 0 {
				t.Errorf("queried payout at the halt: %+v, reads=%d", r, reads)
			}
			height++
			if r := payout(); r.paused || len(r.Findings) != 1 || r.Findings[0].Key != "payout-missed" {
				t.Errorf("missing payout after resumption: %+v", r)
			}
			events = `[{"type":"emission_presence_epoch"}]`
			if r := payout(); r.Err != nil || r.paused || len(r.Findings) != 0 || !strings.Contains(r.Note, "recorded at block 100") {
				t.Errorf("completed payout after resumption: %+v", r)
			}
			for _, bad := range []string{"null", `[{}]`, `[null]`} {
				events = bad
				if r := payout(); r.Err == nil || len(r.Findings) != 0 {
					t.Errorf("unreadable events %s counted as a missed payout", bad)
				}
			}
			events = "[]"
			model = "unrecognized"
			if r := payout(); r.Err == nil || r.paused {
				t.Errorf("unrecognized historical schedule counted as a pause: %+v", r)
			}
		})
	}
}

func TestHaltRequiresOneCompleteMarker(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), "upgrade-info.json")
	a := app{cfg: config{mainnet: true, planHeight: 100, planName: "upgrade", planGraceH: 1, upgradeInfo: path}, now: func() time.Time { return now }}
	for _, suffix := range []string{"{}", "truncated"} {
		if err := os.WriteFile(path, []byte(`{"name":"upgrade","height":100}`+suffix), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now, now); err != nil {
			t.Fatal(err)
		}
		st := newState()
		st.Blocks = blockState{Seen: true, Height: 100, MovedAt: now.Unix()}
		if planned, _ := a.stopPlanned(a.haltView(&st)); planned || st.Halt != nil {
			t.Errorf("incomplete or multiple markers excused the outage: %s", suffix)
		}
	}
}

func TestAlertMessagesKeepPrivateInputsLocal(t *testing.T) {
	const canary = "private-input-marker"
	dir := t.TempDir()
	a := newApp(config{dir: dir, home: dir, unknownN: 1, silentH: 7, readS: 5, envFile: filepath.Join(dir, "settings"), payoutDir: dir,
		restURL: "http://rest.invalid/" + canary}, io.Discard)
	var sent []string
	a.client.Transport = boardWorkloadTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == "POST" {
			var msg struct{ Content string }
			if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
				t.Fatal(err)
			}
			sent = append(sent, msg.Content)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"balance":{"denom":"` + canary + `","amount":"0"}}`))}, nil
	})
	check := func(name string, r checkResult) {
		t.Helper()
		sent = nil
		st := newState()
		if a.reconcile(t.Context(), "http://chat.invalid", &st, []namedResult{{name, r}}) || len(sent) != 1 {
			t.Fatalf("%s: expected one alert, got %v", name, sent)
		}
		if strings.Contains(sent[0], canary) {
			t.Errorf("%s alert included private input", name)
		}
		if a.reconcile(t.Context(), "http://chat.invalid", &st, []namedResult{{name, checkResult{Note: canary}}}) || len(sent) != 2 || strings.Contains(sent[1], canary) {
			t.Errorf("%s recovery included a private note or was missing", name)
		}
	}
	check("blocks", checkResult{Err: errors.New(canary)})
	for _, line := range []string{"time season payout: exit 2: " + canary, canary} {
		if err := os.WriteFile(filepath.Join(dir, "season-payout.alert"), []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "season-payout.log"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		check("payout", a.checkPayout())
	}
	for _, values := range []string{canary + "\nDENDRA_KIT_DEADLINE=invalid", "1\nDENDRA_KIT_DEADLINE=" + canary} {
		if err := os.WriteFile(a.cfg.envFile, []byte("DENDRA_KIT_MIN="+values), 0600); err != nil {
			t.Fatal(err)
		}
		check("kit", a.checkKit(t.Context()))
	}
	a.cfg.balances = []balWatch{{label: "accounts", addr: accountsAddr, min: big.NewInt(100)}}
	check("balance", a.checkBalances(t.Context()))
	check("disk", a.checkDiskPath(dir, "disk", diskStat{}, errors.New(canary)))
	a.runCmd = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "ps" {
			return []byte("id"), nil
		}
		return []byte(`[{"RestartCount":0,"State":{"Status":"` + canary + `","Pid":0,"OOMKilled":false,"ExitCode":1}}]`), nil
	}
	bot := a.checkBot(t.Context())
	if len(bot.Findings) != 1 || bot.Findings[0].Key != "bot-unreadable" {
		t.Errorf("missing immediate alert for an unreadable bot state")
	}
	check("bot", bot)
	node := a.checkMemory(t.Context())
	if node.Err == nil || len(node.Findings) != 0 {
		t.Error("memory counted an unknown container state as down")
	}
	check("memory", node)
}

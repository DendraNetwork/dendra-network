package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/tune"
)

const spareCard = "GPU-12345678-1234-1234-1234-123456789abc, 24564, 6564, Disabled, Disabled, 0, 40, 35.1, 200.0, 555.1"

func TestTuningCard(t *testing.T) {
	for _, change := range [][2]string{
		{"Disabled", "Enabled"}, {"Disabled, 0", "Enabled, 0"}, {"Disabled", "N/A"}, {"6564", "4"},
		{"6564", "30000"}, {" 0,", " 95,"}, {"40,", "87,"}, {"35.1", "200.0"}, {"35.1", "N/A"},
		{"200.0", "0"}, {"555.1", "N/A"}, {"GPU-", "wrong-"}, {"24564", "999999999"},
	} {
		if _, err := parseTuningCard(strings.Replace(spareCard, change[0], change[1], 1)); err == nil {
			t.Errorf("accepted %v", change)
		}
	}
	if _, err := parseTuningCard(spareCard + "\n" + spareCard); err == nil {
		t.Error("accepted a shared engine")
	}
}

func TestKitTuning(t *testing.T) {
	defer enginepkg.SetTuning(nil)
	r := newTuneRig(t)
	d, _, _ := r.deps()
	d.env["DENDRA_TUNING_CARDS"] = "1"
	d.env["DENDRA_TUNING_APPLY"] = "show"
	d.env["OLLAMA_ENDPOINT"] = "http://ollama:11434"
	d.env["DENDRA_TOOLS_IMAGE"] = "ollama/ollama:0.34.4@sha256:" + strings.Repeat("a", 64)
	d.run = func([]string, time.Duration) (int, string, string, error) {
		t.Fatal("the miner called the driver")
		return 0, "", "", nil
	}
	row := spareCard
	dial := func() (net.Conn, error) {
		c, other := net.Pipe()
		sample := row
		go answerTuningCard(other, func(args []string, timeout time.Duration) (int, string, string, error) {
			if len(args) != 3 || args[1] != "--query-gpu=uuid,memory.total,memory.free,display_active,display_mode,utilization.gpu,temperature.gpu,power.draw,power.limit,driver_version" {
				return 1, "", "", nil
			}
			return 0, sample, "", nil
		})
		return c, nil
	}
	v := models.Verdict{Serve: true, Model: "text-24gb", Role: models.RoleWork, ContextTokens: 4096, WeightsHash: strings.Repeat("b", 64), ConfigHash: strings.Repeat("c", 64)}
	calls := 0
	unloads := 0
	fault := ""
	version := d.do
	d.do = func(method, url string, b []byte, h map[string]string, wait time.Duration) ([]byte, int, error) {
		if wait <= 0 || wait > 90*time.Second {
			t.Fatalf("unbounded request: %v", wait)
		}
		switch url {
		case "http://ollama:11434/api/ps":
			mb := 18000
			if fault == "cpu" {
				mb = 0
			}
			if fault == "peak" && calls > 12 {
				mb = 24500
			}
			size := mb
			if fault == "split" {
				size++
			}
			return []byte(fmt.Sprintf(`{"models":[{"name":"%s:latest","size_vram":%d,"size":%d}]}`, v.Model, int64(mb)<<20, int64(size)<<20)), 200, nil
		case "http://ollama:11434/api/generate":
			var body struct {
				Model   string
				Options map[string]int
				Prompt  string
			}
			if err := json.Unmarshal(b, &body); err != nil {
				t.Fatal(err)
			}
			if body.Prompt == "" {
				var release object
				if err := json.Unmarshal(b, &release); err != nil || release["keep_alive"] != float64(0) || body.Model != v.Model {
					t.Fatalf("unload request: %s", b)
				}
				unloads++
				if fault == "release" {
					return nil, 500, nil
				}
				return []byte(`{"done":true}`), 200, nil
			}
			calls++
			if body.Model != v.Model || body.Options["num_ctx"] != int(v.ContextTokens) || body.Options["num_predict"] != 64 || body.Options["top_k"] != 1 || body.Options["temperature"] != 0 || body.Options["seed"] != 0 || body.Options["num_gpu"] != 0 || body.Options["num_batch"] != 0 {
				t.Fatalf("changed request: %s", b)
			}
			dur := 100
			answer := "same"
			if n := body.Options["num_thread"]; n != 0 {
				dur = 50
				if n == 12 {
					dur = 20
					answer = "Same"
				}
				if fault == "words" {
					answer = "same "
				}
				if fault == "prefix" {
					answer = "<think>changed</think>same"
				}
				if fault == "oom" && n == 12 {
					return nil, 500, nil
				}
				if fault == "timeout" {
					r.clock = r.clock.Add(91 * time.Second)
				}
			}
			return []byte(fmt.Sprintf(`{"response":"%s","done":%t,"eval_count":40,"eval_duration":%d}`, answer, fault != "partial", dur)), 200, nil
		}
		return version(method, url, b, h, wait)
	}
	idle := true
	run := func(want bool) string {
		t.Helper()
		line := kitTuning(context.Background(), d, dial, v, func() bool { return idle })
		opts := workContextOptions(v.Model, int(v.ContextTokens))
		if (opts["num_thread"] == 8) != want || !want && opts["num_thread"] != nil {
			t.Fatalf("installed %v: %s", opts, line)
		}
		return line
	}
	idle = false
	run(false)
	if calls != 0 {
		t.Fatal("measured while drawable")
	}
	idle = true
	line := run(false)
	if calls != 19 || !strings.Contains(line, "num_thread=8") || !strings.Contains(line, "Engine defaults in use. DENDRA_TUNING_APPLY=show.") {
		t.Fatalf("no preview: %s", line)
	}
	measured := calls
	if unloads != 1 {
		t.Error("the last trial runner stayed loaded")
	}
	d.env["DENDRA_TUNING_APPLY"] = "on"
	idle = false
	run(true)
	if calls != measured {
		t.Fatal("measured a valid profile twice")
	}
	if unloads != 1 {
		t.Error("a cache hit unloaded the model")
	}
	pstore := tune.Store{Dir: r.dir}
	p, err := pstore.Load(v.Model)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []func(*tune.Profile){
		func(p *tune.Profile) { p.Settings.NumThread = 9 },
		func(p *tune.Profile) { n := 1; p.Settings.NumGPU = &n },
		func(p *tune.Profile) { p.TunedRate = p.BaselineRate * 1.02 },
		func(p *tune.Profile) { p.PeakMB = 24564 },
		func(p *tune.Profile) { p.ContextTokens++ },
	} {
		copy := p
		bad(&copy)
		if err := pstore.Save(copy); err != nil {
			t.Fatal(err)
		}
		run(false)
	}
	if err := pstore.Save(p); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"DENDRA_TUNING_APPLY", "DENDRA_TUNING_CARDS", "DENDRA_GPU_UUID", tuneOffEnv} {
		old := d.env[key]
		d.env[key] = map[string]string{"DENDRA_TUNING_APPLY": "yes", "DENDRA_TUNING_CARDS": "2", "DENDRA_GPU_UUID": "GPU-other", tuneOffEnv: "1"}[key]
		run(false)
		d.env[key] = old
	}
	row = strings.Replace(spareCard, "Disabled", "Enabled", 1)
	run(false)
	row = spareCard
	v.Serve = false
	run(false)
	v.Serve = true
	v.CardNotice = "pressure"
	run(false)
	v.CardNotice = ""
	if calls != measured {
		t.Fatal("unexpected measurement")
	}
	for _, change := range []func(){
		func() { row = strings.Replace(row, "123456789abc", "123456789abd", 1) },
		func() { row = strings.Replace(row, "555.1", "556.1", 1) },
		func() { d.env["DENDRA_TOOLS_IMAGE"] = strings.Replace(d.env["DENDRA_TOOLS_IMAGE"], "aaaa", "bbbb", 1) },
		func() { r.version = "0.35.0" },
		func() { v.Model = "text-32gb" },
		func() { v.ContextTokens = 8192 },
		func() { v.ConfigHash = strings.Repeat("d", 64) },
		func() { v.WeightsHash = strings.Repeat("e", 64) },
	} {
		change()
		idle = false
		run(false)
		if calls != measured {
			t.Fatal("the miner was drawable")
		}
		idle = true
		run(true)
		if calls == measured {
			t.Fatal("a change did not trigger a new measurement")
		}
		measured = calls
	}
	for _, f := range []string{"cpu", "split", "partial", "words", "prefix", "oom", "peak", "release", "timeout"} {
		fault = f
		calls = 0
		d.env["DENDRA_TUNING_DIR"] = t.TempDir()
		run(false)
		if (f == "cpu" || f == "split") != (calls == 0) {
			t.Errorf("%s: unexpected generation count %d", f, calls)
		}
		if f == "timeout" && calls > 7 {
			t.Error("continued after the deadline")
		}
		if p, err := (tune.Store{Dir: tuneDir(d.env)}).Load(v.Model); err == nil && !p.Settings.IsZero() {
			t.Errorf("%s saved %+v", f, p)
		}
	}
}

func TestKitStartupHoldsPresence(t *testing.T) {
	dir := t.TempDir()
	m := miner{dir: dir}
	ctx := context.Background()
	available := func(context.Context, *chaincli.Chain) bool { return true }
	check := func(want bool) {
		t.Helper()
		release, ok := m.tuningWindow(ctx, available)
		defer release()
		if ok != want {
			t.Fatalf("window open %v, want %v", ok, want)
		}
		if ok {
			if unlock, err := lockMinerFile(dir, ".presence.lock"); err == nil {
				unlock()
				t.Fatal("presence could be renewed during measurement")
			}
		}
	}
	check(true)
	unlock, err := lockMinerFile(dir, ".presence.lock")
	if err != nil {
		t.Fatal(err)
	}
	check(false)
	unlock()
	if err := os.WriteFile(m.journalPath(), []byte(`{"job":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := os.WriteFile(m.journalPath(), []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/drain", []byte("requested"), 0600); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestKitStartupSkipsPending(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DENDRA_TUNING_DIR", dir)
	t.Setenv("DENDRA_TUNING_CARDS", "1")
	t.Setenv("DENDRA_TUNING_APPLY", "show")
	m := miner{dir: dir, model: "text-24gb"}
	m.engine.Model = m.model
	gate := &fixedGate{v: served(4096)}
	m.serving.gate = gate
	if err := os.WriteFile(m.journalPath(), []byte(`{"job":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	line := m.startKitTuning(context.Background())
	if len(gate.asked) != 0 || !strings.Contains(line, "deferred") {
		t.Fatalf("checked weights for a pending job: %s", line)
	}
}

// The default costs nothing at a start: no lock, no chain reading, no weights, and a profile left by an earlier choice
// is not used any more.
func TestKitTuningOffByDefault(t *testing.T) {
	defer enginepkg.SetTuning(nil)
	dir := t.TempDir()
	t.Setenv("DENDRA_TUNING_DIR", dir)
	t.Setenv("DENDRA_TUNING_CARDS", "1")
	t.Setenv("DENDRA_TUNING_APPLY", "off")
	enginepkg.SetTuning(&enginepkg.Tuning{Model: "text-24gb", ForContext: 4096, NumThread: 8})
	m := miner{dir: dir, model: "text-24gb"}
	m.engine.Model = m.model
	gate := &fixedGate{v: served(4096)}
	m.serving.gate = gate
	line := m.startKitTuning(context.Background())
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 || len(gate.asked) != 0 || line != tuningOff || !strings.Contains(line, "DENDRA_TUNING_APPLY=show") {
		t.Fatalf("a start with tuning off did more than say so: %v %v %q", files, err, line)
	}
	opts := object{}
	if enginepkg.ApplyTuning(opts, "text-24gb", 4096); len(opts) != 0 {
		t.Fatalf("an earlier choice survived: %v", opts)
	}
}

func TestKitTuningReport(t *testing.T) {
	r := newTuneRig(t)
	d, out, _ := r.deps()
	d.env["DENDRA_TUNING_APPLY"] = "off"
	board := status.NewBoard()
	_ = board.Set("settings", object{"models": []string{"text-24gb"}})
	_ = board.SetField("settings", "tuning", "num_thread=8, preview")
	doc, err := board.Document(nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(d.root+status.DefaultPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := status.Write(d.root+status.DefaultPath, doc); err != nil {
		t.Fatal(err)
	}
	if tuneMain(d, nil) != exitStopped || !strings.Contains(out.String(), "num_thread=8, preview") {
		t.Fatal(out.String())
	}
}

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/supervise"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

func TestRunRefusesAtStartup(t *testing.T) {
	dir := t.TempDir()
	networks := filepath.Join(dir, "networks")
	keys := filepath.Join(dir, "keys")
	for _, d := range []string{networks, keys} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	conf := filepath.Join(dir, "dendra-miner.conf")
	write := func(path, text string) {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"--config", conf, "--networks", networks, "--keydir", keys, "--status", filepath.Join(dir, "status.json")}
	// The serve guard reads an engine; these refusals all come before it, and one that reached it would pass.
	old := serveGuard
	reached := false
	serveGuard = func(selftest.Guard) int { reached = true; return selftest.GuardOK }
	defer func() { serveGuard = old }()
	network := "chain_id=miner-bench\nnode=tcp://127.0.0.1:1\nrelay=http://127.0.0.1:1\n"
	for _, c := range []struct {
		name, settings, network string
		extra                   []string
	}{
		{"absent settings", "", "", nil},
		{"unknown key", "network=bench\nOLLAMA_MODEL=x\n", "", nil},
		{"absent network file", "network=bench\n", "", nil},
		{"models from the registry", "network=bench\n", network, nil},
		{"no identity name", "network=bench\nmodels=bench-model\n", network, nil},
		{"owner mode without an identity name", "network=bench\nmodels=bench-model\nowner=dendra1pyysjzgfpyysjzgfpyysjzgfpyysjzgf8u0rc0\n", network, nil},
		{"unsafe identity name", "network=bench\nmodels=bench-model\n", network, []string{"--id", "../x"}},
	} {
		_ = os.Remove(conf)
		_ = os.Remove(filepath.Join(networks, "bench.conf"))
		if c.settings != "" {
			write(conf, c.settings)
		}
		if c.network != "" {
			write(filepath.Join(networks, "bench.conf"), c.network)
			netsigtest.Sign(t, networks, "bench")
		}
		if got := runCLI(append(append([]string{}, args...), c.extra...)); got != exitRefused || reached {
			t.Fatalf("%s: exit %d (serve guard reached: %v), want %d before the guard", c.name, got, reached, exitRefused)
		}
	}
	t.Run("CPU-only judge reaches the serve guard", func(t *testing.T) {
		write(conf, "network=bench\nengine=http://ollama-cpu:11434\nmodels="+defaultJudgeModel+"\njudge=on\n")
		write(filepath.Join(networks, "bench.conf"), network)
		netsigtest.Sign(t, networks, "bench")
		reached = false
		serveGuard = func(g selftest.Guard) int {
			reached = true
			if !g.JudgeOn || g.JudgeModel != defaultJudgeModel || g.Model != g.JudgeModel {
				t.Fatalf("run did not select the dedicated CPU judge guard: %+v", g)
			}
			return selftest.GuardRefused
		}
		if code := runCLI(append(args, "--id", "cpu-judge")); code != exitRefused || !reached {
			t.Fatalf("CPU judge startup exit %d, guard reached %v", code, reached)
		}
	})

}

func TestStatusVerb(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	if got := statusCLI([]string{"--file", path, "--json"}); got != exitUnproven {
		t.Fatal("unread status is not unproven", got)
	}
	if got := statusCLI([]string{"--file", path, "--health"}); got != exitFailed {
		t.Fatal("unread status is healthy", got)
	}
	if got := statusCLI([]string{"--file", path}); got != exitUnproven {
		t.Fatal("status without flags should report the unread document", got)
	}
	d, _ := status.NewBoard().Document([]supervise.State{{Name: "daemon", Core: true, Running: true}}, time.Now())
	if err := status.Write(path, d); err != nil {
		t.Fatal(err)
	}
	if got := statusCLI([]string{"--file", path, "--health"}); got != exitStopped {
		t.Fatal("fresh status is unhealthy", got)
	}
	if got := statusCLI([]string{"--file", path, "--json"}); got != exitStopped {
		t.Fatal("fresh status unreadable", got)
	}
	if got := statusCLI([]string{"--file", path}); got != exitStopped {
		t.Fatal("fresh status unreadable without flags", got)
	}
	if got := statusCLI([]string{"--file", path, "--json", "--health"}); got != exitRefused {
		t.Fatal("status accepted conflicting modes", got)
	}
}

// TestBootstrapWaitsForRegistration: no bootstrap deposit is owed before the registration, one is once registered,
// and none after a complete round.
func TestBootstrapWaitsForRegistration(t *testing.T) {
	b := status.NewBootstrapDeposits()
	now := time.Now()
	if bootstrapDue(false, b, now) {
		t.Fatal("a bootstrap round is owed before the registration")
	}
	if !bootstrapDue(true, b, now) {
		t.Fatal("no bootstrap round is owed once registered")
	}
	for _, k := range status.BootstrapKinds {
		if err := b.Record(k, "ok"); err != nil {
			t.Fatal(err)
		}
	}
	b.CloseRound(now)
	if bootstrapDue(true, b, now.Add(time.Minute)) {
		t.Fatal("a bootstrap round is owed before renewal")
	}
}

// TestNotesKeepTheirNames: the seat's notes land in the judge block under the names the self-test reads.
func TestNotesKeepTheirNames(t *testing.T) {
	b := status.NewBoard()
	note := noteInto(b)
	for _, name := range []string{selftest.JudgeMemoryKey, selftest.JudgeDeclarationKey, "chain_epoch"} {
		note(name, map[string]any{"at": 1})
	}
	note("presence", map[string]any{"result": "proven", "height": 42})
	d, err := b.Document(nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var judge, presence map[string]any
	if json.Unmarshal(d.Blocks["judge"], &judge) != nil || judge[selftest.JudgeMemoryKey] == nil || judge[selftest.JudgeDeclarationKey] == nil {
		t.Fatalf("judge block: %s", d.Blocks["judge"])
	}
	if json.Unmarshal(d.Blocks["presence"], &presence) != nil || presence["chain_epoch"] == nil || presence["result"] != "proven" {
		t.Fatalf("presence block: %s", d.Blocks["presence"])
	}
}

// TestRevealStateInTheDataVolume: `run` keeps the reveal state beside the state document, in the data volume
// (G127), one file per identity, never in /tmp nor in the keys directory.
func TestRevealStateInTheDataVolume(t *testing.T) {
	if got := revealStatePath(status.DefaultPath, "dm1abc"); got != "/data/state/reveal-dm1abc.json" {
		t.Fatal(got)
	}
	if got := revealStatePath("/srv/x/status.json", "dm1abc"); got != "/srv/x/reveal-dm1abc.json" {
		t.Fatal(got)
	}
}

func TestCPUJudgeSettings(t *testing.T) {
	for _, test := range []struct {
		model, judge string
		valid        bool
	}{
		{defaultJudgeModel, "on", true}, {"text-8gb", "on", false}, {defaultJudgeModel, "off", false},
	} {
		s, err := config.Parse("kit.conf", []byte("engine=http://ollama-cpu:11434\nmodels="+test.model+"\njudge="+test.judge+"\n"))
		if !test.valid {
			if err == nil {
				t.Fatal("accepted shared CPU engine for", test)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		env := selftest.Env{}
		settingsSelftestEnv(env, selftest.Options{}, s)
		if guard := selftest.GuardFromEnv(env); !guard.JudgeOn || guard.JudgeModel != s.Models[0] {
			t.Fatalf("the CPU judge self-test lost its model: %+v", guard)
		}
		// docker exec starts with the container environment. A previous runCLI test may have set these.
		for _, k := range []string{"OLLAMA_ENDPOINT", "OLLAMA_MODEL", "DENDRA_MINER_JUDGE", "DENDRA_JUDGE_MODEL_ID"} {
			t.Setenv(k, "")
			if err := os.Unsetenv(k); err != nil {
				t.Fatal(err)
			}
		}
		old := verbSettings
		verbSettings = s
		t.Cleanup(func() { verbSettings = old })
		t.Setenv("DENDRA_SERVE_GUARD_WAIT_S", "0")
		if got := selftestCLI([]string{"--serve-guard"}); got != exitStopped {
			t.Fatalf("the installed CPU judge failed its serve guard: %d", got)
		}
		wish := servedWish(s)
		if registrationRole(s) != identity.RoleJudge || len(wish.Work) != 0 || !wish.Judge || wish.Embedder == "" {
			t.Fatalf("CPU judge registration role %s, declaration %+v", registrationRole(s), wish)
		}
	}
}

func TestStatusModelNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	board := status.NewBoard()
	e := workmodel.Lookup("text-12gb")
	if err := board.Set("models", object{"wanted": []string{e.ID}, "loaded": e.Tag}); err != nil {
		t.Fatal(err)
	}
	doc, err := board.Document([]supervise.State{{Name: "daemon", Core: true, Running: true}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err = status.Write(path, doc); err != nil {
		t.Fatal(err)
	}
	human := captureMinerStdout(t, statusCLI, []string{"--file", path})
	raw := captureMinerStdout(t, statusCLI, []string{"--file", path, "--json"})
	if !json.Valid([]byte(raw)) || !strings.Contains(raw, e.ID) || !strings.Contains(raw, e.Tag) || strings.Contains(human, e.ID) || strings.Contains(human, e.Tag) || strings.Count(human, e.Name) < 2 {
		t.Fatal("status must translate both the tag and the id only in the human report")
	}
}

package models

import (
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
)

func TestCardPolicyBothGateEntries(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	uuid := "GPU-11111111-2222-3333-4444-555555555555"
	mb := int64(16000)
	d := hw.Detail{At: now.Unix(), CardsState: "read", Cards: []hw.Card{{Fingerprint: hw.Fingerprint(uuid), Numbers: map[string]*int64{"memory_total_mb": &mb}}}}
	if err := hw.Write(dir, d); err != nil {
		t.Fatal(err)
	}
	if err := workmodel.Record(dir, d); err != nil {
		t.Fatal(err)
	}
	if _, err := workmodel.UpdateBudget(dir, strings.NewReader(uuid+" 16000 15000"), true, now, ""); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"DENDRA_CHAIN_ID": "dendra", "DENDRA_INIT_MODEL": "text-48gb"}
	g := GateFromEnv(func(k string) string { return env[k] })
	g.cardDir = dir
	for _, id := range []string{"text-12gb", "text-48gb"} {
		a := g.CheckIn(Registry{}, false, RoleWork, id, id)
		if a.Serve {
			t.Fatalf("edited initializer accepted for %s", id)
		}
		b := g.Verdict(nil, RoleWork, id, id)
		if a.Serve || b.Serve || a.Why() != b.Why() || !strings.Contains(a.CardReason, "kit chose text-12gb") {
			t.Fatal(a, b)
		}
	}
	g.initializer = "text-12gb"
	if v := g.CheckIn(Registry{}, false, RoleWork, "text-12gb", "text-48gb"); v.Serve {
		t.Fatal("engine alias opened a higher class")
	}
	if v := g.Verdict(nil, RoleWork, "text-12gb", "text-48gb"); v.Serve {
		t.Fatal("engine alias served a higher class")
	}
	if v := g.CheckIn(Registry{}, false, RoleWork, "text-48gb", "text-48gb"); v.Serve {
		t.Fatal(v)
	}
	if v := g.CheckIn(Registry{}, false, RoleWork, "text-12gb", "text-12gb"); !v.Serve {
		t.Fatal(v)
	}
	if v := g.CheckIn(Registry{}, false, RoleJudge, "judge", "judge"); !v.Serve {
		t.Fatal(v)
	}
	env["DENDRA_CARD_PAUSED"] = "1"
	paused := GateFromEnv(func(k string) string { return env[k] })
	paused.cardDir = dir
	paused.initializer = "text-12gb"
	if v := paused.CardVerdict(RoleWork, "text-12gb", "text-12gb"); v.Serve {
		t.Fatal("absent slot still serves from its old hardware report")
	}
	if v := paused.CardVerdict(RoleJudge, "judge", "judge"); !v.Serve {
		t.Fatal(v)
	}
	env["DENDRA_CHAIN_ID"] = "dendra-testnet"
	g = GateFromEnv(func(k string) string { return env[k] })
	if v := g.CheckIn(Registry{}, false, RoleWork, "text-48gb", "text-48gb"); !v.Serve {
		t.Fatal(v)
	}
}

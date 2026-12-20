//go:build linux

package minerapp

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestAutoStakePage(t *testing.T) {
	s := rig(t)
	doc := fmt.Sprintf(stakeDoc, operator, operator, true, "99980000", "500000000")
	put(t, slotDir(s), "stake-read", `{"auto_stake":{"mode":"off"},"auto_stake_paused":true,`+doc[1:])
	body := exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil).Body.String()
	for _, want := range []string{"Automatic staking", `value="off" selected`, "receives no jobs", "DNDR", "a local withdrawal is pending"} {
		if !strings.Contains(body, want) {
			t.Errorf("stake page lacks %q", want)
		}
	}
	put(t, slotDir(s), "stake-read", `{"auto_stake":{"mode":"target","target_udndr":23123456},`+doc[1:])
	body = exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil).Body.String()
	if !strings.Contains(body, `value="target" selected`) || !strings.Contains(body, `value="23.123456"`) {
		t.Fatal("the saved target was not shown in DNDR")
	}
}

func TestAutoStakePageSave(t *testing.T) {
	s := rig(t)
	c, tab := login(t, s)
	run := s.install.run
	var saved []string
	s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) >= 5 && args[4] == "auto-stake" {
			saved = append(saved, strings.Join(args[1:], " "))
			return []byte(`{"schema":1,"ok":true,"result":"Automatic staking saved."}`), nil
		}
		return run(ctx, args...)
	}
	for _, bad := range []string{"0", "10000000000001", "1.5", "18446744073709551616"} {
		if r := exchange(s, "POST", "/action", stakeCmd("stake-auto-target", bad), c, tab, nil); r.Code != 409 {
			t.Fatalf("invalid target %q accepted: %d", bad, r.Code)
		}
	}
	if r := exchange(s, "POST", "/action", stakeCmd("stake-auto-target", "25000001"), "", "", nil); r.Code != 403 {
		t.Fatal("unauthenticated save was not refused")
	}
	if r := exchange(s, "POST", "/action", stakeCmd("stake-auto-target", "25000001"), c, tab, nil); r.Code != 200 {
		t.Fatalf("save failed: %d %s", r.Code, r.Body)
	}
	if got, want := strings.Join(saved, "\n"), secondID+" "+minerBin+" stake auto-stake target 25000001"; got != want {
		t.Fatalf("policy commands = %q, want %q", got, want)
	}
}

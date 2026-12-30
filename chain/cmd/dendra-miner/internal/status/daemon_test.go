package status

import (
	"testing"
	"time"
)

func TestBootstrapDepositsRetried(t *testing.T) {
	b := NewBootstrapDeposits()
	now := time.Unix(1000, 0)
	if !b.Due(now) || b.Status()["next_at"] != nil {
		t.Fatal("a fresh miner owes its deposits now")
	}
	_ = b.Record("pub", "refused")
	_ = b.Record("attest", "ok")
	b.CloseRound(now)
	if b.Due(now.Add(59*time.Second)) || !b.Due(now.Add(60*time.Second)) || b.Status()["next_at"] != int64(1060) {
		t.Fatal("the first retry is a minute later:", b.Status())
	}
	for i := 0; i < 10; i++ {
		b.CloseRound(now)
	}
	if b.delay != BootstrapRetryMax {
		t.Fatal("the delay doubles up to an hour:", b.delay)
	}
	if b.Record("faucet", "ok") == nil {
		t.Fatal("an unknown kind recorded")
	}
	_ = b.Record("pub", "exists")
	b.CloseRound(now)
	if !b.Complete() || b.Due(now) || b.Status()["next_at"] != nil || b.Status()["pub"] != "exists" {
		t.Fatal(b.Status())
	}
}

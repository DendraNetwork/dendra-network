package main

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/cardattest"
)

type countingRenewer struct{ n atomic.Int32 }

func (c *countingRenewer) RenewCard() bool { c.n.Add(1); return true }

// The task renews at its start, then once per period; owner mode and a missing Registrar have no task.
func TestCardAttestTaskRenewsEveryPeriod(t *testing.T) {
	synctest.Test(t, testCardAttestTaskRenewsEveryPeriod)
}

func testCardAttestTaskRenewsEveryPeriod(t *testing.T) {
	if cardAttestTasks("dendra1owner", &countingRenewer{}, time.Millisecond) != nil {
		t.Fatal("owner mode has a card attestation task")
	}
	if cardAttestTasks("", nil, time.Millisecond) != nil {
		t.Fatal("a task without a Registrar")
	}
	r := &countingRenewer{}
	tasks := cardAttestTasks("", r, 40*time.Millisecond)
	if len(tasks) != 1 || tasks[0].Name != "cardattest" || tasks[0].Core {
		t.Fatalf("%+v", tasks)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var beats atomic.Int32
	if err := tasks[0].Run(ctx, func() { beats.Add(1) }); err != nil {
		t.Fatal(err)
	}
	if n := r.n.Load(); n != 3 || beats.Load() != n {
		t.Fatalf("%d renewals and %d beats in 100 ms at a 40 ms period", n, beats.Load())
	}
	if cardattest.Period != 6*time.Hour {
		t.Fatalf("the renewal period is %s", cardattest.Period)
	}
}

// run_verb.go starts the task with the Registrar, in its self-registration branch only, at cardattest.Period, and
// gives that Registrar the client of the identity it opened.
func TestRunStartsTheCardAttestTaskWithTheRegistrar(t *testing.T) {
	b, err := os.ReadFile("run_verb.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	branch := strings.Index(src, `if op.Owner == "" {`)
	self := strings.Index(src, `r := &identity.Registrar{`)
	owner := strings.Index(src, `"reason": "owner mode"`)
	task := strings.Index(src, `tasks = append(tasks, cardAttestTasks(op.Owner, r, cardattest.Period)...)`)
	client := strings.Index(src, `Attest: cardattest.Open(environment(), op.Chain, op.Address, *keydir)`)
	if branch < 0 || self < branch || strings.TrimSpace(src[branch+len(`if op.Owner == "" {`):self]) != "" {
		t.Fatal("the Registrar is not the first thing of the self-registration branch")
	}
	if owner < 0 || task < 0 || client < 0 || !(self < client && client < task && task < owner) ||
		strings.Count(src, "cardAttestTasks(") != 1 || strings.Count(src, "cardattest.Open(") != 1 {
		t.Fatalf("the task or the client is not where the self-registration is: %d %d %d %d", self, client, task, owner)
	}
}

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/jobwalk"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/reveal"
)

// listJobCalls counts the list-job calls the fake chain received.
func listJobCalls(f *sealedFake) int {
	return strings.Count(f.read("calls.log"), "query jobs list-job")
}

// A page that fails once is read again instead of dropping the pass, and a listing that keeps failing names what
// dendrad said (audit of the judges, kit.md section 0: one failed call among the pages dropped the whole pass,
// and the log said only "list-job unreadable").
func TestJudgeJobsRetriesAPageAndNamesTheCause(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 10)
	f.set("list-job", `{"job":[{"job_id":"job1","miner_id":"dm1primary","state":"paid+disputed"}],"pagination":{"next_key":"k2"}}`)
	f.set("list-job-2", `{"job":[{"job_id":"job2","miner_id":"dm1primary","state":"paid"}],"pagination":{}}`)
	f.set("list-page2-fails-once", 1)
	w := f.worker(t.TempDir())
	jobs, err := w.chain.judgeJobs()
	if err != nil || len(jobs) != 2 || jobs[0].id != "job1" || jobs[1].id != "job2" {
		t.Fatalf("a page that failed once dropped the listing: %v %+v", err, jobs)
	}
	before := listJobCalls(f)
	f.set("list-unreadable", 1)
	_, err = w.chain.judgeJobs()
	if err == nil || !strings.Contains(err.Error(), "list-job unreadable") || !strings.Contains(err.Error(), "node down") {
		t.Fatalf("the cause of an unread listing was not named: %v", err)
	}
	if got := listJobCalls(f) - before; got != 3 {
		t.Fatalf("a failing page was tried %d times, want 3", got)
	}
}

// The judge and the reveal worker of one process read the listing once (audit of the judges, kit.md section 0: two
// full walks ran all the time). A listing at a fixed height, the withdrawal's, is never the shared one.
func TestJudgeAndRevealShareOneWalk(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 10)
	f.set("list-job", reviewListJob)
	w := f.worker(t.TempDir())
	w.walks = &jobwalk.Shared{Fresh: time.Minute}
	if jobs, err := w.listJobs(); err != nil || len(jobs) != 1 {
		t.Fatalf("judge listing: %v %+v", err, jobs)
	}
	rows, err := reveal.ListJobs(&w.chain.Chain, w.walks)
	if err != nil || len(rows) != 1 || rows[0].ID != "job1" || rows[0].Primary != "dm1primary" {
		t.Fatalf("reveal listing: %v %+v", err, rows)
	}
	if got := listJobCalls(f); got != 1 {
		t.Fatalf("%d list-job calls for one judge pass and one reveal round, want 1", got)
	}
	if _, err := w.chain.judgeJobsFrom(w.walks, "--height", "9"); err != nil || listJobCalls(f) != 2 {
		t.Fatalf("the listing at a fixed height was not read on its own: %v, %d calls", err, listJobCalls(f))
	}
}

// A node that refuses block_results (the public gate, rpc-gate/rpcgate.go) is named as such: the jury clock cannot
// be read there, so no seal goes out, and the log says why instead of "exit status 1".
func TestBlockResultsRefusalIsNamed(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 10)
	f.set("block-results-refused", 1)
	w := f.worker(t.TempDir())
	_, err := w.chain.blockEvents(5)
	if err == nil {
		t.Fatal("a refused block_results read as events")
	}
	for _, want := range []string{"refuses block_results", "method not allowed", "jury clock", "synced node"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not say %q", err, want)
		}
	}
}

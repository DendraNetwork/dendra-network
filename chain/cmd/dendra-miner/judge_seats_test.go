package main

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/jobwalk"
)

// The JudgeSeats query (x/jobs/keeper/query_judge_seats.go and proto/dendra/jobs/v1/query.proto, on the chain branch
// of the judges): a judge reads its open seats instead of walking every job ever opened. The fake answers it as
// dendrad's autocli prints it: proto field names, 64-bit integers as strings, enums by name, empty fields left out
// (client/v2/autocli/query.go, aminojson with EnumAsString).

func seatsCalls(f *sealedFake) int {
	return strings.Count(f.read("calls.log"), "query jobs judge-seats")
}

// listJobsLogged runs one listJobs and returns what it printed.
func listJobsLogged(t *testing.T, w *judgeWorker) ([]judgeJob, string, error) {
	t.Helper()
	logFile, err := os.CreateTemp(t.TempDir(), "judge-log")
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	old := os.Stdout
	os.Stdout = logFile
	jobs, listErr := w.listJobs()
	os.Stdout = old
	if _, err := logFile.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(logFile)
	return jobs, string(got), listErr
}

// A chain that answers JudgeSeats gives the judge its seats, page after page, each job read once (its audit and its
// redo seat are one job), a job gone since left out, and the job list is not walked.
func TestJudgeSeatsReplaceTheWalk(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 10)
	f.set("list-job", reviewListJob)
	f.set("seats", `{"seats":[{"job_id":"job1","jury":"JURY_KIND_AUDIT","anchored_height":"7","sealed_jury":true,"round":"1","commit_end":"20","reveal_end":"40"},{"job_id":"job1","jury":"JURY_KIND_REDO"}],"height":"10","next_key":"job1__redo"}`)
	f.set("seats-job1__redo", `{"seats":[{"job_id":"job2","jury":"JURY_KIND_AUDIT"},{"job_id":"gone","jury":"JURY_KIND_AUDIT"}],"height":"10"}`)
	f.set("job-job1", `{"job":{"job_id":"job1","miner_id":"dm1primary","state":"open+paid+optimistic+disputed","dispute_height":"8"}}`)
	f.set("job-job2", `{"job":{"job_id":"job2","miner_id":"dm1other","state":"paid+disputed+resolved"}}`)
	w := f.worker(t.TempDir())
	w.walks = &jobwalk.Shared{Fresh: time.Minute}
	jobs, err := w.listJobs()
	if err != nil || len(jobs) != 2 {
		t.Fatalf("the seats did not give the jobs: %v %+v", err, jobs)
	}
	if j := jobs[0]; j.id != "job1" || j.primary != "dm1primary" || !j.disputed || j.resolved || j.height != 8 {
		t.Fatalf("job1 read from its seat: %+v", j)
	}
	if j := jobs[1]; j.id != "job2" || j.primary != "dm1other" || j.disputed || !j.resolved {
		t.Fatalf("job2 read from its seat: %+v", j)
	}
	if got := listJobCalls(f); got != 0 {
		t.Fatalf("%d list-job calls beside an answered JudgeSeats, want 0", got)
	}
	calls := f.read("calls.log")
	if seatsCalls(f) != 2 || !strings.Contains(calls, "--start-after job1__redo") || !strings.Contains(calls, "-- dm1juror") {
		t.Fatalf("JudgeSeats was not asked for this miner, page after page:\n%s", calls)
	}
	if n := strings.Count(calls, "query jobs get-job"); n != 3 {
		t.Fatalf("%d get-job calls for three seated jobs, want 3:\n%s", n, calls)
	}
}

// A dendrad built before the query, or a chain that does not route it (the mainnet before the judges' upgrade),
// gives the walk, with its replayed pages, and is not asked again on every pass. The three answers are the ones of
// the shipped code: cobra's unknown command, baseapp's unknown query path (abci.go, read by client/query.go as
// codes.Unknown), and grpc-go's unknown method (codes.Unimplemented, server.go).
func TestUnknownJudgeSeatsFallsBackToTheWalk(t *testing.T) {
	for _, said := range []string{
		"",
		`Error: rpc error: code = Unknown desc = unknown query path: unknown request`,
		`Error: rpc error: code = Unimplemented desc = unknown method JudgeSeats for service dendra.jobs.v1.Query`,
	} {
		f := newSealedFake(t)
		f.set("height", 10)
		f.set("list-job", `{"job":[{"job_id":"job1","miner_id":"dm1primary","state":"paid+disputed"}],"pagination":{"next_key":"k2"}}`)
		f.set("list-job-2", `{"job":[{"job_id":"job2","miner_id":"dm1primary","state":"paid"}],"pagination":{}}`)
		f.set("list-page2-fails-once", 1)
		if said != "" {
			f.set("seats-err", said)
		}
		w := f.worker(t.TempDir())
		for pass := 1; pass <= 2; pass++ {
			jobs, err := w.listJobs()
			if err != nil || len(jobs) != 2 || jobs[0].id != "job1" || jobs[1].id != "job2" {
				t.Fatalf("%q, pass %d: the walk did not take over: %v %+v", said, pass, err, jobs)
			}
		}
		if got := seatsCalls(f); got != 1 {
			t.Fatalf("%q: JudgeSeats asked %d times in two passes, want 1", said, got)
		}
	}
}

// A JudgeSeats the chain knows but that does not read (the node down, an answer without its height, a seat that names
// no job, a page key that does not move, a seated job that does not read or reads as another job) gives the walk for
// this pass, says why once, and is asked again next pass. job is the get-job answer for job1, "err" a failed read.
func TestUnreadJudgeSeatsFallsBackAndSaysWhy(t *testing.T) {
	const seat = `{"seats":[{"job_id":"job1","jury":"JURY_KIND_AUDIT"}],"height":"10"}`
	for _, c := range []struct{ name, seats, err, job, want string }{
		{"node down", "", "Error: rpc error: code = Unavailable desc = node down", "", "node down"},
		{"no height", `{"seats":[]}`, "", "", "height"},
		{"bad job id", `{"seats":[{"job_id":"","jury":"JURY_KIND_AUDIT"}],"height":"10"}`, "", "", "seat"},
		{"page loops", `{"height":"10","next_key":"k"}`, "", "", "its own key"},
		{"job unread", seat, "", "err", "get-job job1 unreadable"},
		{"another job", seat, "", `{"job":{"job_id":"job9","miner_id":"dm1primary","state":"paid+disputed"}}`, "answered the job"},
	} {
		f := newSealedFake(t)
		f.set("height", 10)
		f.set("list-job", reviewListJob)
		if c.seats != "" {
			f.set("seats", c.seats)
			f.set("seats-k", c.seats)
		}
		if c.err != "" {
			f.set("seats-err", c.err)
		}
		switch c.job {
		case "":
		case "err":
			f.set("job-err", 1)
		default:
			f.set("job-job1", c.job)
		}
		w := f.worker(t.TempDir())
		jobs, said, err := listJobsLogged(t, w)
		if err != nil || len(jobs) != 1 || jobs[0].id != "job1" || listJobCalls(f) != 1 {
			t.Fatalf("%s: the walk did not take over: %v %+v", c.name, err, jobs)
		}
		if !strings.Contains(said, "JudgeSeats") || !strings.Contains(said, c.want) {
			t.Fatalf("%s: the cause was not said (want %q): %q", c.name, c.want, said)
		}
		_, again, _ := listJobsLogged(t, w)
		if strings.Contains(again, "JudgeSeats") {
			t.Fatalf("%s: the same cause was logged twice: %q", c.name, again)
		}
		if got := seatsCalls(f); got < 2 {
			t.Fatalf("%s: a failed JudgeSeats was not asked again on the next pass (%d calls)", c.name, got)
		}
	}
}

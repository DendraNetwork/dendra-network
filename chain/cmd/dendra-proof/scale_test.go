package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The release tree contains the binary and the Dockerfile. The private tree
// also carries Compose and the host bench that exercises its probe.
func TestImage(t *testing.T) {
	if _, err := os.Stat("../../../build_public_repo.sh"); os.IsNotExist(err) {
		t.Skip("private host tree unavailable")
	}
	root := "../../.."
	host := "dendra/ops/hote/mainnet-host/proof/"
	for path, want := range map[string][]string{
		host + "Dockerfile":             {"CGO_ENABLED=0 go build", "./cmd/dendra-proof", "from scratch", "user 10010:10010", "entrypoint [\"/usr/local/bin/dendra-proof\"]"},
		host + "compose.yml":            {"\n    read_only: true\n", "cap_drop: [ALL]", "no-new-privileges:true", "--healthcheck=http://127.0.0.1:8090/health"},
		".github/workflows/release.yml": {"-f " + host + "Dockerfile", "check_image.py dendra-proof"},
		"build_public_repo.sh":          {host + "Dockerfile"},
	} {
		b, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range want {
			if !strings.Contains(strings.ToLower(string(b)), strings.ToLower(s)) {
				t.Errorf("%s is missing %q", path, s)
			}
		}
	}
}

func TestLargeListing(t *testing.T) {
	if testing.Short() || os.Getenv("DENDRA_MEASURE_PROOF") != "1" {
		t.Skip("set DENDRA_MEASURE_PROOF=1 for the 200,000-job replay")
	}
	r := sample()
	r.put("socket /status", status(3))
	for page := 0; page < 400; page++ {
		jobs := make([]object, 500)
		for i := range jobs {
			jobs[i] = object{"job_id": fmt.Sprintf("job-%06d", page*500+i), "state": "open+paid", "miner_id": "miner-1", "fee": "14", "client": "private-client"}
		}
		pg := object{}
		if page < 399 {
			pg["next_key"] = fmt.Sprint(page + 1)
		}
		pageDoc := object{"job": jobs, "pagination": pg}
		data, _ := json.Marshal(pageDoc)
		suffix := ""
		if page > 0 {
			suffix = fmt.Sprint("&pagination.key=", page)
		}
		r.put("2 "+jobsPath+"job?pagination.limit=500"+suffix, json.RawMessage(data))
		if page == 0 {
			jobs[0]["state"] = "open+disputed"
			data, _ = json.Marshal(pageDoc)
		}
		r.put("3 "+jobsPath+"job?pagination.limit=500"+suffix, json.RawMessage(data))
	}
	r.put("/block_results?height=3", result(object{"height": "3", "txs_results": nil, "finalize_block_events": []object{event("audit_requested", "job_id", "job-000000")}}))
	r.put("3 "+jobsPath+"job/job-000000", object{"job": object{"job_id": "job-000000", "state": "open+disputed", "miner_id": "miner-1", "fee": "14"}})
	s, p := r.service()
	measure := func(h int64) []job {
		clear(p.reads)
		start := time.Now()
		jobs := s.listJobs(t.Context(), h)
		elapsed := time.Since(start)
		if len(jobs) != 200000 {
			t.Fatalf("got %d jobs at %d", len(jobs), h)
		}
		n := 0
		for _, count := range p.reads {
			n += count
		}
		t.Logf("Go height %d, %d jobs, %d requests, %s", h, len(jobs), n, elapsed)
		return jobs
	}
	measure(2)
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	t.Logf("Go live heap with both fixture sets: %d MiB", m.HeapAlloc>>20)
	changed := measure(3)
	if p.reads["3 "+jobsPath+"job?pagination.limit=500"] != 0 || p.reads["3 "+jobsPath+"job/job-000000"] != 1 {
		t.Fatal("did not read just the change")
	}
	full := measure(3)
	if !reflect.DeepEqual(changed, full) {
		t.Fatal("the incremental and full tables differ")
	}
}

// pages answers a listing of any size without holding it.
type pages struct{ jobs int }

func (p pages) RoundTrip(req *http.Request) (*http.Response, error) {
	from := 0
	if key := req.URL.Query().Get("pagination.key"); key != "" {
		n, err := strconv.Atoi(key)
		if err != nil || n < 0 || n > p.jobs {
			return nil, fmt.Errorf("invalid pagination key %q", key)
		}
		from = n
	}
	var b bytes.Buffer
	b.WriteString(`{"job":[`)
	for i := from; i < min(from+pageSize, p.jobs); i++ {
		if i > from {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"job_id":"w%032x","client":"dendra1-client-%030d","miner_id":"dm1-miner-%015d","fee":"100000","state":"open+paid+optimistic",`+
			`"model_id":"text-8gb","judge_model_id":"qwen3:30b-a3b-instruct-2507-q4_K_M","embed_model_id":"nomic-embed-text","dispute_height":"0"}`, i, i%50, i%200)
	}
	next := "null"
	if from+pageSize < p.jobs {
		next = fmt.Sprintf(`"%d"`, from+pageSize)
	}
	fmt.Fprintf(&b, `],"pagination":{"next_key":%s}}`, next)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(&b), Header: http.Header{"Grpc-Metadata-X-Cosmos-Block-Height": {"2"}}}, nil
}

// A million jobs is the bound of the listing. The memory of the container (proof/compose.yml) is set from this measure.
func TestMillionJobs(t *testing.T) {
	if testing.Short() || os.Getenv("DENDRA_MEASURE_PROOF") != "1" {
		t.Skip("set DENDRA_MEASURE_PROOF=1 for the million-job measure")
	}
	s := newService(config{mainnet: true, rest: "http://rest", rpc: "http://rpc", eventRPC: "http://rpc"})
	s.reader.client.Transport = pages{maxRows}
	debug.SetMemoryLimit(240 << 20) // GOMEMLIMIT of the image
	start := time.Now()
	jobs := s.listJobs(t.Context(), 2)
	if len(jobs) != maxRows {
		t.Fatalf("got %d jobs, want %d", len(jobs), maxRows)
	}
	listed := time.Since(start)
	start = time.Now()
	summarize(jobs, nil, nil, "", 2)
	_, miners := credits(jobs, [3]uint64{500, 1500, 10000}, true, 2)
	transparency(jobs, nil, true, 2, 0, false)
	summed := time.Since(start)
	state, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Skip("not measured:", err)
	}
	_, peak, _ := strings.Cut(string(state), "VmHWM:")
	peak, _, _ = strings.Cut(peak, "\n")
	t.Logf("%d jobs of %d miners: listed in %s, summed in %s, at most %s of memory", len(jobs), len(miners), listed, summed, strings.TrimSpace(peak))
}
